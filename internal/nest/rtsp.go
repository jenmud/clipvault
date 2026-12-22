package nest

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/sdp/v3"

	"clipvault/internal/mp4"
)

// Older cameras, the ones still in the Nest app, stream over RTSP. Google moves them all to
// WebRTC when that app retires on 25 January 2027; after that this file can go.

type rtspConn struct {
	conn    net.Conn
	r       *bufio.Reader
	mu      sync.Mutex // guards writes and seq
	seq     int
	session string
}

// dialRTSP connects, picks the H.264 and AAC tracks and starts feeding packets into s.
func dialRTSP(ctx context.Context, raw string, s *Stream) error {
	u, err := url.Parse(raw)
	if err != nil {
		return errors.New("Google returned an unreadable RTSP address")
	}
	u.User = nil
	host, port, secure := u.Hostname(), u.Port(), u.Scheme == "rtsps"
	if port == "" {
		if port = "554"; secure {
			port = "322"
		}
	}
	d := &net.Dialer{Timeout: 10 * time.Second}
	addr := net.JoinHostPort(host, port)
	c := &rtspConn{}
	if secure {
		c.conn, err = (&tls.Dialer{NetDialer: d, Config: &tls.Config{ServerName: host}}).DialContext(ctx, "tcp", addr)
	} else {
		c.conn, err = d.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return err
	}
	s.media = func() { _ = c.conn.Close() }
	c.r = bufio.NewReaderSize(c.conn, 64<<10)
	_ = c.conn.SetDeadline(time.Now().Add(15 * time.Second))

	h, body, err := c.do("DESCRIBE", u.String(), "Accept: application/sdp")
	if err != nil {
		return err
	}
	base := h.Get("Content-Base")
	if base == "" {
		base = u.String()
	}
	tracks, err := parseSDP(body, s)
	if err != nil {
		return err
	}
	sound := map[byte]bool{} // interleaved channel -> is it the audio one?
	keepalive := 60
	for i, t := range tracks {
		h, _, err := c.do("SETUP", join(base, t.control), fmt.Sprintf("Transport: RTP/AVP/TCP;unicast;interleaved=%d-%d", i*2, i*2+1))
		if err != nil {
			return err
		}
		ch := i * 2 // the server may answer with another channel
		if _, v, ok := strings.Cut(h.Get("Transport"), "interleaved="); ok {
			if n, err := strconv.Atoi(v[:len(v)-len(strings.TrimLeft(v, "0123456789"))]); err == nil {
				ch = n
			}
		}
		sound[byte(ch)] = t.audio
		id, opts, _ := strings.Cut(h.Get("Session"), ";")
		if c.session = strings.TrimSpace(id); c.session == "" {
			return errors.New("rtsp: no session")
		}
		if _, v, ok := strings.Cut(opts, "timeout="); ok {
			if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > 5 {
				keepalive = n
			}
		}
	}
	// Video can start before the answer to PLAY, so the read loop below takes both.
	if err := c.send("PLAY", base, "Range: npt=0.000-"); err != nil {
		return err
	}
	_ = c.conn.SetDeadline(time.Time{})
	go func() {
		tick := time.NewTicker(time.Duration(keepalive) * time.Second / 2)
		defer tick.Stop()
		for {
			select {
			case <-s.done:
				_ = c.send("TEARDOWN", base)
				_ = c.conn.Close()
				return
			case <-tick.C:
				_ = c.send("OPTIONS", base)
			}
		}
	}()
	go func() { s.finish(c.read(s, sound)) }()
	return nil
}

func (c *rtspConn) send(method, target string, headers ...string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.seq++
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s RTSP/1.0\r\nCSeq: %d\r\nUser-Agent: ClipVault\r\n", method, target, c.seq)
	if c.session != "" {
		fmt.Fprintf(&b, "Session: %s\r\n", c.session)
	}
	for _, h := range headers {
		b.WriteString(h + "\r\n")
	}
	b.WriteString("\r\n")
	_ = c.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	_, err := io.WriteString(c.conn, b.String())
	return err
}

func (c *rtspConn) do(method, target string, headers ...string) (textproto.MIMEHeader, []byte, error) {
	if err := c.send(method, target, headers...); err != nil {
		return nil, nil, err
	}
	h, body, err := c.response()
	if err != nil {
		return nil, nil, fmt.Errorf("rtsp %s: %w", method, err)
	}
	return h, body, nil
}

func (c *rtspConn) response() (textproto.MIMEHeader, []byte, error) {
	tp := textproto.NewReader(c.r)
	line, err := tp.ReadLine()
	if err != nil {
		return nil, nil, err
	}
	h, err := tp.ReadMIMEHeader()
	if err != nil {
		return nil, nil, err
	}
	var body []byte
	if n, _ := strconv.Atoi(h.Get("Content-Length")); n > 0 {
		if n > 1<<20 {
			return nil, nil, errors.New("oversized answer")
		}
		body = make([]byte, n)
		if _, err := io.ReadFull(c.r, body); err != nil {
			return nil, nil, err
		}
	}
	proto, status, _ := strings.Cut(line, " ")
	if !strings.HasPrefix(proto, "RTSP/") || !strings.HasPrefix(status, "200") {
		return nil, nil, fmt.Errorf("the camera answered %q", line)
	}
	return h, body, nil
}

// read handles everything after PLAY: media frames ($, channel, length, data) and answers.
func (c *rtspConn) read(s *Stream, sound map[byte]bool) error {
	for {
		_ = c.conn.SetReadDeadline(time.Now().Add(30 * time.Second))
		head, err := c.r.Peek(4)
		if err != nil {
			return err
		}
		if head[0] != '$' {
			if string(head) != "RTSP" {
				return errors.New("rtsp: lost track of the stream")
			}
			if _, _, err := c.response(); err != nil {
				return err
			}
			continue
		}
		ch, n := head[1], int(binary.BigEndian.Uint16(head[2:]))
		_, _ = c.r.Discard(4)
		b := make([]byte, n)
		if _, err := io.ReadFull(c.r, b); err != nil {
			return err
		}
		audio, ok := sound[ch]
		if !ok {
			continue // RTCP
		}
		p := &rtp.Packet{}
		if p.Unmarshal(b) == nil {
			s.push(audio, p)
		}
	}
}

func join(base, control string) string {
	switch {
	case control == "" || control == "*":
		return base
	case strings.Contains(control, "://"):
		return control
	case strings.HasSuffix(base, "/") || strings.HasPrefix(control, "/"):
		return base + control
	}
	return base + "/" + control
}

type rtspTrack struct {
	control string
	audio   bool
}

// parseSDP finds the video and audio tracks and records their codec settings on s.
func parseSDP(body []byte, s *Stream) ([]rtspTrack, error) {
	var d sdp.SessionDescription
	if err := d.Unmarshal(body); err != nil {
		return nil, fmt.Errorf("rtsp: unreadable stream description: %w", err)
	}
	var out []rtspTrack
	video := false
	for _, m := range d.MediaDescriptions {
		if len(m.MediaName.Formats) == 0 {
			continue
		}
		pt := m.MediaName.Formats[0] + " "
		var codec string
		params := map[string]string{}
		for _, a := range m.Attributes {
			v, ok := strings.CutPrefix(a.Value, pt)
			switch {
			case ok && a.Key == "rtpmap":
				codec = v
			case ok && a.Key == "fmtp":
				for _, kv := range strings.Split(v, ";") {
					k, v, _ := strings.Cut(strings.TrimSpace(kv), "=")
					params[strings.ToLower(k)] = v
				}
			}
		}
		control, _ := m.Attribute("control")
		parts := strings.Split(codec, "/")
		switch name := strings.ToUpper(parts[0]); {
		case name == "H264" && !video:
			video = true
			a, b, _ := strings.Cut(params["sprop-parameter-sets"], ",")
			if sps, err := base64.StdEncoding.DecodeString(a); err == nil && len(sps) > 4 {
				if pps, err := base64.StdEncoding.DecodeString(b); err == nil && len(pps) > 0 {
					s.SPS, s.PPS = sps, pps
				}
			}
			out = append(out, rtspTrack{control: control})
		case name == "MPEG4-GENERIC" && s.Audio == nil && strings.EqualFold(params["mode"], "AAC-hbr"):
			cfg, err := hex.DecodeString(params["config"])
			if err != nil || len(cfg) < 2 || len(cfg) > 64 || len(parts) < 2 {
				continue
			}
			rate, _ := strconv.Atoi(parts[1])
			if rate <= 0 {
				continue
			}
			channels := 1
			if len(parts) > 2 {
				channels, _ = strconv.Atoi(parts[2])
			}
			s.Audio = &mp4.Audio{Rate: uint32(rate), Channels: uint16(channels), Config: cfg}
			out = append(out, rtspTrack{control: control, audio: true})
		}
	}
	if !video {
		return nil, errors.New("the camera offered no H.264 video")
	}
	return out, nil
}
