package recorder

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"
	wm "github.com/pion/webrtc/v4/pkg/media"
	"github.com/pion/webrtc/v4/pkg/media/h264reader"
	"github.com/pion/webrtc/v4/pkg/media/oggreader"

	"clipvault/internal/events"
	"clipvault/internal/media"
	"clipvault/internal/nest"
)

// google stands in for Google: token, device list, Pub/Sub and live streams with real media.
type google struct {
	t       *testing.T
	rtspURL string
	msgs    chan string
	h264    []byte
	ogg     []byte

	mu      sync.Mutex
	n       int
	stopped map[string]string // session -> device
	opened  map[string]string
	acks    int
	revoked bool
	refuse  bool // to extend streams
	extends int
}

const proj = "enterprises/proj/devices/"

func (g *google) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	reply := func(v any) { json.NewEncoder(w).Encode(v) }
	switch {
	case r.URL.Path == "/token":
		g.mu.Lock()
		bad := g.revoked
		g.mu.Unlock()
		if bad {
			w.WriteHeader(400)
			reply(map[string]string{"error": "invalid_grant", "error_description": "Token has been expired or revoked."})
			return
		}
		reply(map[string]any{"access_token": "tok", "refresh_token": "refresh", "expires_in": 3599})
	case r.Header.Get("Authorization") != "Bearer tok":
		w.WriteHeader(401)
	case r.URL.Path == "/enterprises/proj/devices":
		dev := func(id, name, proto string) map[string]any {
			return map[string]any{"name": proj + id, "parentRelations": []any{map[string]string{"displayName": name}},
				"traits": map[string]any{"sdm.devices.traits.Info": map[string]string{"customName": ""},
					"sdm.devices.traits.CameraLiveStream": map[string]any{"supportedProtocols": []string{proto}}}}
		}
		reply(map[string]any{"devices": []any{dev("front", "Front Door", "WEB_RTC"), dev("back", "Back Door", "WEB_RTC"), dev("yard", "Backyard", "RTSP"),
			map[string]any{"name": proj + "thermostat", "traits": map[string]any{}}}})
	case strings.HasSuffix(r.URL.Path, ":pull"):
		select {
		case m := <-g.msgs:
			reply(map[string]any{"receivedMessages": []any{map[string]any{"ackId": "a", "message": map[string]string{"data": base64.StdEncoding.EncodeToString([]byte(m))}}}})
		case <-time.After(300 * time.Millisecond):
			reply(map[string]any{})
		case <-r.Context().Done():
		}
	case strings.HasSuffix(r.URL.Path, ":acknowledge"):
		g.mu.Lock()
		g.acks++
		g.mu.Unlock()
		reply(map[string]any{})
	case strings.HasSuffix(r.URL.Path, ":executeCommand"):
		dev := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/"+proj), ":executeCommand")
		var in struct {
			Command string
			Params  map[string]string
		}
		json.NewDecoder(r.Body).Decode(&in)
		_, name, _ := strings.Cut(in.Command, "CameraLiveStream.")
		g.mu.Lock()
		g.n++
		sess := fmt.Sprintf("s%d", g.n)
		switch name {
		case "GenerateWebRtcStream", "GenerateRtspStream":
			g.opened[sess] = dev
		case "StopWebRtcStream":
			g.stopped[in.Params["mediaSessionId"]] = dev
		case "StopRtspStream":
			g.stopped[in.Params["streamExtensionToken"]] = dev
		case "ExtendWebRtcStream":
			g.extends++
			if g.refuse {
				g.mu.Unlock()
				w.WriteHeader(400)
				reply(map[string]any{"error": map[string]any{"code": 400, "message": "Extending is not supported", "status": "FAILED_PRECONDITION"}})
				return
			}
		}
		g.mu.Unlock()
		switch name {
		case "GenerateWebRtcStream":
			reply(map[string]any{"results": map[string]string{"answerSdp": g.answer(in.Params["offerSdp"]), "mediaSessionId": sess}})
		case "GenerateRtspStream":
			reply(map[string]any{"results": map[string]any{"streamUrls": map[string]string{"rtspUrl": g.rtspURL}, "streamExtensionToken": sess}})
		default:
			reply(map[string]any{})
		}
	default:
		w.WriteHeader(404)
	}
}

// answer plays the camera's side of a WebRTC call and loops the test video.
func (g *google) answer(offer string) string {
	a, v, ap := strings.Index(offer, "m=audio"), strings.Index(offer, "m=video"), strings.Index(offer, "m=application")
	if a < 0 || a > v || v > ap {
		g.t.Errorf("offer must list audio, video, application in that order")
	}
	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		g.t.Error(err)
		return ""
	}
	g.t.Cleanup(func() { pc.Close() })
	vt, _ := webrtc.NewTrackLocalStaticSample(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264}, "v", "s")
	at, _ := webrtc.NewTrackLocalStaticSample(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus}, "a", "s")
	pc.AddTrack(at)
	pc.AddTrack(vt)
	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: offer}); err != nil {
		g.t.Error(err)
	}
	ans, err := pc.CreateAnswer(nil)
	if err != nil {
		g.t.Error(err)
	}
	done := webrtc.GatheringCompletePromise(pc)
	pc.SetLocalDescription(ans)
	<-done
	pc.OnConnectionStateChange(func(s webrtc.PeerConnectionState) {
		if s != webrtc.PeerConnectionStateConnected {
			return
		}
		go func() {
			for pc.ConnectionState() == webrtc.PeerConnectionStateConnected {
				rd, _ := h264reader.NewReader(bytes.NewReader(g.h264))
				tick := time.NewTicker(time.Second / 15)
				for {
					n, err := rd.NextNAL()
					if err != nil {
						break
					}
					d := time.Duration(0)
					if n.UnitType == h264reader.NalUnitTypeCodedSliceIdr || n.UnitType == h264reader.NalUnitTypeCodedSliceNonIdr {
						<-tick.C
						d = time.Second / 15
					}
					if vt.WriteSample(wm.Sample{Data: n.Data, Duration: d}) != nil {
						return
					}
				}
				tick.Stop()
			}
		}()
		go func() {
			for pc.ConnectionState() == webrtc.PeerConnectionStateConnected {
				rd, _, err := oggreader.NewWith(bytes.NewReader(g.ogg))
				if err != nil {
					return
				}
				for {
					page, _, err := rd.ParseNextPage()
					if err != nil {
						break
					}
					if bytes.HasPrefix(page, []byte("OpusTags")) {
						continue
					}
					at.WriteSample(wm.Sample{Data: page, Duration: 20 * time.Millisecond})
					time.Sleep(20 * time.Millisecond)
				}
			}
		}()
	})
	return pc.LocalDescription().SDP
}

func (g *google) event(dev string, at time.Time, kinds ...string) {
	ev := map[string]any{}
	for _, k := range kinds {
		ev[k] = map[string]string{"eventSessionId": "x", "eventId": "y"}
	}
	b, _ := json.Marshal(map[string]any{"eventId": "1", "timestamp": at.UTC().Format(time.RFC3339Nano),
		"resourceUpdate": map[string]any{"name": proj + dev, "events": ev}})
	g.msgs <- string(b)
}

const (
	person = "sdm.devices.events.CameraPerson.Person"
	motion = "sdm.devices.events.CameraMotion.Motion"
	sound  = "sdm.devices.events.CameraSound.Sound"
)

func ff(t *testing.T, args ...string) []byte {
	t.Helper()
	cmd := exec.Command("ffmpeg", append([]string{"-hide_banner", "-loglevel", "error"}, args...)...)
	var errb bytes.Buffer
	cmd.Stderr = &errb
	out, err := cmd.Output()
	if err != nil {
		t.Skipf("ffmpeg can't make test media: %v %s", err, errb.String())
	}
	return out
}

func setup(t *testing.T) (*google, *Recorder, string) {
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("needs ffmpeg and ffprobe")
	}
	g := &google{t: t, msgs: make(chan string, 10), stopped: map[string]string{}, opened: map[string]string{}}
	g.h264 = ff(t, "-f", "lavfi", "-i", "testsrc2=s=640x480:r=15", "-t", "4", "-pix_fmt", "yuv420p", "-c:v", "libx264",
		"-profile:v", "baseline", "-preset", "ultrafast", "-g", "15", "-bsf:v", "h264_mp4toannexb", "-f", "h264", "-")
	g.ogg = ff(t, "-f", "lavfi", "-i", "sine=f=440:r=48000", "-t", "4", "-c:a", "libopus", "-ac", "2", "-page_duration", "20000", "-f", "ogg", "-")
	srv := httptest.NewServer(g)
	t.Cleanup(srv.Close)

	root, data := t.TempDir(), t.TempDir()
	n := nest.New(nest.Config{ProjectID: "proj", ClientID: "id", ClientSecret: "secret",
		Subscription: "projects/p/subscriptions/s", TokenFile: filepath.Join(data, "nest-token.json")})
	n.TokenURL, n.SDMURL, n.PubSubURL = srv.URL+"/token", srv.URL, srv.URL
	if err := n.Exchange(context.Background(), nest.CodeFrom("https://www.google.com/?code=4/abc&scope=x")); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(filepath.Join(data, "nest-token.json")); st.Mode().Perm() != 0o600 {
		t.Errorf("token file mode %v", st.Mode())
	}
	m, _ := media.New(filepath.Join(data, "thumbs"), "ffmpeg")
	r := New(Options{Root: root, Length: 4 * time.Second, Max: 7 * time.Second,
		Triggers: map[nest.Trigger]bool{nest.Person: true, nest.Motion: true}},
		n, m, events.NewBroker(), slog.New(slog.NewTextHandler(testWriter{t}, nil)))
	r.SetRecording(true)
	return g, r, root
}

type testWriter struct{ t *testing.T }

func (w testWriter) Write(p []byte) (int, error) {
	w.t.Log(strings.TrimSpace(string(p)))
	return len(p), nil
}

func eventually(t *testing.T, what string, d time.Duration, f func() bool) {
	t.Helper()
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if f() {
			return
		}
	}
	t.Fatalf("timed out: %s", what)
}

func probe(t *testing.T, path string) (streams string, secs float64) {
	t.Helper()
	b, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "stream=codec_name,width,height", "-of", "csv=p=0", path).CombinedOutput()
	if err != nil {
		t.Fatalf("ffprobe: %v %s", err, b)
	}
	d, _ := exec.Command("ffprobe", "-v", "error", "-show_entries", "format=duration", "-of", "csv=p=0", path).Output()
	fmt.Sscan(string(d), &secs)
	// Decode every frame: a clip that merely has a good header is no use.
	if out, err := exec.Command("ffmpeg", "-v", "error", "-xerror", "-i", path, "-f", "null", "-").CombinedOutput(); err != nil || len(out) > 0 {
		t.Errorf("decode %s: %v %s", filepath.Base(path), err, out)
	}
	return strings.Join(strings.Fields(string(b)), " "), secs
}

// inSync checks that picture and sound start and stop together.
func inSync(t *testing.T, path string) {
	t.Helper()
	b, _ := exec.Command("ffprobe", "-v", "error", "-show_entries", "stream=start_time,duration", "-of", "csv=p=0", path).Output()
	var vs, vd, as, ad float64
	if _, err := fmt.Sscanf(strings.ReplaceAll(string(b), ",", " "), "%f %f\n%f %f", &vs, &vd, &as, &ad); err != nil {
		t.Fatalf("%v in %q", err, b)
	}
	if d := as - vs; d < -0.15 || d > 0.15 {
		t.Errorf("sound starts %.2fs from the picture", d)
	}
	if d := as + ad - vs - vd; d < -0.4 || d > 0.4 {
		t.Errorf("sound ends %.2fs from the picture", d)
	}
}

func one(t *testing.T, pattern string) string {
	t.Helper()
	m, _ := filepath.Glob(pattern)
	if len(m) != 1 {
		t.Fatalf("%s: found %v", pattern, m)
	}
	return m[0]
}

func TestEventsBecomeClips(t *testing.T) {
	g, r, root := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.Run(ctx); close(done) }()
	eventually(t, "listening", 5*time.Second, func() bool { return r.Status().State == Listening && r.Status().Cameras == 3 })

	g.event("back", time.Now().Add(-time.Hour), motion) // stale
	g.event("back", time.Now(), sound)                  // not a chosen trigger
	at := time.Now()
	g.event("front", at, motion)
	g.event("back", at, motion)
	eventually(t, "two at once", 5*time.Second, func() bool { return len(r.Status().Active) == 2 })
	time.Sleep(3 * time.Second)
	g.event("front", time.Now(), person) // extends and upgrades front only
	eventually(t, "clips saved", 20*time.Second, func() bool { return r.Status().State == Listening })

	stamp := at.Local().Format("20060102-150405")
	front := one(t, filepath.Join(root, "front_door", "*"))
	back := one(t, filepath.Join(root, "back_door", "*"))
	if filepath.Base(front) != stamp+"_person.mp4" || filepath.Base(back) != stamp+"_motion.mp4" {
		t.Errorf("names: %s, %s", front, back)
	}
	fs, fd := probe(t, front)
	bs, bd := probe(t, back)
	inSync(t, front)
	inSync(t, back)
	if want := "h264,640,480 aac"; fs != want || bs != want {
		t.Errorf("streams: %q, %q", fs, bs)
	}
	if bd < 2.5 || bd > 5 || fd < bd+1 || fd > 8 {
		t.Errorf("durations: front %.1f, back %.1f", fd, bd)
	}
	g.mu.Lock()
	if len(g.opened) != 2 || fmt.Sprint(g.opened) != fmt.Sprint(g.stopped) || g.acks < 4 {
		t.Errorf("opened %v, stopped %v, acks %d", g.opened, g.stopped, g.acks)
	}
	g.mu.Unlock()

	// Shutting down mid-clip still saves it.
	g.event("back", time.Now(), motion)
	eventually(t, "part file", 10*time.Second, func() bool {
		m, _ := filepath.Glob(filepath.Join(root, "back_door", "*.part"))
		if len(m) != 1 {
			return false
		}
		st, err := os.Stat(m[0])
		return err == nil && st.Size() > 50_000
	})
	cancel()
	<-done
	if m, _ := filepath.Glob(filepath.Join(root, "back_door", "*.mp4")); len(m) != 2 {
		t.Errorf("after shutdown: %v", m)
	}
}

func TestWithoutFFmpegAndMaxLength(t *testing.T) {
	_, r, _ := setup(t)
	r.media, _ = media.New(t.TempDir(), "")
	r.opt.Max = 3 * time.Second
	out, err := r.Once(context.Background(), "front door", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	s, d := probe(t, out)
	if s != "h264,640,480 opus" || d < 1.5 || d > 4 {
		t.Errorf("%q %.1fs", s, d)
	}
	if _, err := r.Once(context.Background(), "garage", time.Second); err == nil || !strings.Contains(err.Error(), "Back Door, Backyard, Front Door") {
		t.Errorf("unknown camera: %v", err)
	}
}

func TestExpiredSignIn(t *testing.T) {
	g, r, _ := setup(t)
	g.revoked = true
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.Run(ctx); close(done) }()
	eventually(t, "problem shown", 3*time.Second, func() bool { return strings.Contains(r.Status().Problem, "clipvault connect") })
	g.mu.Lock()
	g.revoked = false
	g.mu.Unlock()
	eventually(t, "recovers", 10*time.Second, func() bool { return r.Status().State == Listening })
	cancel()
	<-done
}

func TestSalvage(t *testing.T) {
	_, r, root := setup(t)
	os.MkdirAll(filepath.Join(root, "front_door"), 0o755)
	p := filepath.Join(root, "front_door", "20261222-101500.mp4.part")
	ff(t, "-f", "lavfi", "-i", "testsrc=s=320x240:r=10", "-t", "2", "-c:v", "libx264", "-pix_fmt", "yuv420p", "-movflags", "frag_keyframe+empty_moov", "-f", "mp4", p)
	old := time.Now().Add(-time.Hour)
	os.Chtimes(p, old, old)
	r.salvage()
	one(t, filepath.Join(root, "front_door", "20261222-101500_motion.mp4"))
}

// rtspServer is a minimal camera: ffmpeg makes the RTP packets, this wraps them in RTSP.
func rtspServer(t *testing.T) string {
	video, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	audio, _ := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	sdpFile := filepath.Join(t.TempDir(), "cam.sdp")
	// zerolatency: x264 otherwise holds back about a frame per processor core, and the sound runs ahead.
	pub := exec.Command("ffmpeg", "-loglevel", "error", "-re", "-f", "lavfi", "-i", "testsrc2=s=1280x720:r=15", "-re", "-f", "lavfi", "-i", "sine=f=440:r=16000",
		"-map", "0:v", "-c:v", "libx264", "-preset", "ultrafast", "-tune", "zerolatency", "-pix_fmt", "yuv420p", "-g", "15", "-flags", "+global_header", "-f", "rtp", "rtp://"+video.LocalAddr().String()+"?pkt_size=1300",
		"-map", "1:a", "-c:a", "aac", "-flags", "+global_header", "-f", "rtp", "rtp://"+audio.LocalAddr().String(), "-sdp_file", sdpFile)
	if err := pub.Start(); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pub.Process.Kill(); pub.Wait(); ln.Close(); video.Close(); audio.Close() })
	var sdp []byte
	eventually(t, "ffmpeg stream description", 10*time.Second, func() bool {
		sdp, _ = os.ReadFile(sdpFile)
		return bytes.Count(sdp, []byte("a=fmtp")) == 2
	})
	desc := strings.ReplaceAll(string(sdp), "\r\n", "\n")
	desc = strings.Replace(desc, "a=rtpmap:96 ", "a=control:trackID=0\na=rtpmap:96 ", 1)
	desc = strings.Replace(desc, "a=rtpmap:97 ", "a=control:trackID=1\na=rtpmap:97 ", 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		var mu sync.Mutex
		r := textproto.NewReader(bufio.NewReader(c))
		for {
			line, err := r.ReadLine()
			if err != nil {
				return
			}
			h, _ := r.ReadMIMEHeader()
			f := strings.Fields(line)
			extra, body := "", ""
			switch f[0] {
			case "DESCRIBE":
				extra, body = "Content-Base: "+f[1]+"/\r\n", desc
			case "SETUP":
				// Answer with other channels than asked for, as real servers may.
				ch := "10-11"
				if strings.HasSuffix(f[1], "/trackID=1") {
					ch = "12-13"
				} else if !strings.HasSuffix(f[1], "auth=g.0.streamingToken/trackID=0") {
					t.Errorf("SETUP address %q", f[1])
				}
				extra = "Transport: RTP/AVP/TCP;unicast;interleaved=" + ch + "\r\nSession: 42;timeout=6\r\n"
			default:
				if h.Get("Session") != "42" {
					t.Errorf("%s without session", f[0])
				}
			}
			mu.Lock()
			fmt.Fprintf(c, "RTSP/1.0 200 OK\r\nCSeq: %s\r\n%sContent-Length: %d\r\n\r\n%s", h.Get("CSeq"), extra, len(body), body)
			mu.Unlock()
			if f[0] == "PLAY" {
				for ch, u := range map[byte]*net.UDPConn{10: video, 12: audio} {
					go func() {
						b := make([]byte, 2000)
						u.SetReadDeadline(time.Now().Add(20 * time.Millisecond))
						for _, err := u.Read(b); err == nil; _, err = u.Read(b) { // packets from before PLAY
						}
						u.SetReadDeadline(time.Time{})
						for {
							n, err := u.Read(b[4:])
							if err != nil {
								return
							}
							b[0], b[1], b[2], b[3] = '$', ch, byte(n>>8), byte(n)
							mu.Lock()
							_, err = c.Write(b[:4+n])
							mu.Unlock()
							if err != nil {
								return
							}
						}
					}()
				}
			}
		}
	}()
	return "rtsp://" + ln.Addr().String() + "/cam?auth=g.0.streamingToken"
}

func TestRTSPCamera(t *testing.T) {
	g, r, _ := setup(t)
	g.rtspURL = rtspServer(t)
	out, err := r.Once(context.Background(), "Backyard", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	s, d := probe(t, out)
	if s != "h264,1280,720 aac" || d < 3 || d > 7 {
		t.Errorf("%q %.1fs", s, d)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	inSync(t, out)
	if len(g.stopped) != 1 {
		t.Errorf("stream not released: %v", g.stopped)
	}
}
