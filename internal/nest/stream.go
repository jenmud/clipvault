package nest

import (
	"context"
	"errors"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/interceptor"
	"github.com/pion/rtcp"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"

	"clipvault/internal/mp4"
)

// MaxStream is how long one Google stream may be used. Sessions last five minutes and battery
// doorbells can't extend them, so clips stay inside a single session.
const MaxStream = 4*time.Minute + 30*time.Second

// Packet is one piece of live media.
type Packet struct {
	Sound bool
	RTP   *rtp.Packet
	At    time.Time // when it arrived
}

// Stream is one live camera session.
type Stream struct {
	Packets  <-chan Packet
	Audio    *mp4.Audio // nil when the camera sends no sound
	SPS, PPS []byte     // H.264 parameters, when the camera announces them up front

	packets  chan Packet
	done     chan struct{}
	end      sync.Once
	err      error
	keyframe func()
	media    func() // stops the media connection
	hangup   func(context.Context) error
	extend   func(context.Context) error
	closed   sync.Once
}

func newStream() *Stream {
	ch := make(chan Packet, 4096)
	return &Stream{Packets: ch, packets: ch, done: make(chan struct{}), keyframe: func() {}, media: func() {}}
}

func (s *Stream) push(sound bool, p *rtp.Packet) {
	select {
	case s.packets <- Packet{sound, p, time.Now()}:
	case <-s.done:
	}
}

func (s *Stream) finish(err error) { s.end.Do(func() { s.err = err; close(s.done) }) }

// Done is closed when the camera ends the stream. Err then says why.
func (s *Stream) Done() <-chan struct{} { return s.done }
func (s *Stream) Err() error            { return s.err }

// RequestKeyframe asks the camera for a full picture.
func (s *Stream) RequestKeyframe() { s.keyframe() }

// Extend gives the session five more minutes. Battery cameras refuse. Don't call it together with Close.
func (s *Stream) Extend(ctx context.Context) error { return s.extend(ctx) }

// Relay returns a second stream with packets that came out of s. It starts with old; the caller
// passes on the rest with Feed and says with End when there is no more. Closing it leaves s open.
func (s *Stream) Relay(old []Packet) *Stream {
	ch := make(chan Packet, len(old)+4096)
	for _, p := range old {
		ch <- p
	}
	return &Stream{Packets: ch, packets: ch, done: make(chan struct{}), Audio: s.Audio, SPS: s.SPS, PPS: s.PPS,
		keyframe: s.keyframe, media: func() {}, hangup: func(context.Context) error { return nil }}
}

// Feed passes a packet to a relay. It waits while the reader is far behind.
func (s *Stream) Feed(p Packet) {
	select {
	case s.packets <- p:
	case <-s.done:
	}
}

// End ends a relay.
func (s *Stream) End(err error) { s.finish(err) }

// Close stops the media and tells Google the session is over.
func (s *Stream) Close() {
	s.closed.Do(func() {
		s.finish(nil)
		s.media()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = s.hangup(ctx)
	})
}

// Open starts a live stream from the camera.
func (c *Client) Open(ctx context.Context, cam Camera) (*Stream, error) {
	if cam.WebRTC {
		return c.openWebRTC(ctx, cam)
	}
	return c.openRTSP(ctx, cam)
}

// dockerNet holds Docker's usual bridge addresses. Offering them only slows the connection down.
var dockerNet = net.IPNet{IP: net.IP{172, 16, 0, 0}, Mask: net.CIDRMask(12, 32)}

func newPeer() (*webrtc.PeerConnection, error) {
	m := &webrtc.MediaEngine{}
	if err := m.RegisterCodec(webrtc.RTPCodecParameters{PayloadType: 101, RTPCodecCapability: webrtc.RTPCodecCapability{
		MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2, SDPFmtpLine: "minptime=10;useinbandfec=1",
	}}, webrtc.RTPCodecTypeAudio); err != nil {
		return nil, err
	}
	for i, profile := range []string{"42001f", "42e01f", "640032"} {
		if err := m.RegisterCodec(webrtc.RTPCodecParameters{PayloadType: webrtc.PayloadType(96 + i), RTPCodecCapability: webrtc.RTPCodecCapability{
			MimeType: webrtc.MimeTypeH264, ClockRate: 90000,
			SDPFmtpLine:  "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=" + profile,
			RTCPFeedback: []webrtc.RTCPFeedback{{Type: "goog-remb"}, {Type: "ccm", Parameter: "fir"}, {Type: "nack"}, {Type: "nack", Parameter: "pli"}},
		}}, webrtc.RTPCodecTypeVideo); err != nil {
			return nil, err
		}
	}
	ir := &interceptor.Registry{} // asks for lost packets again, sends receiver reports
	if err := webrtc.RegisterDefaultInterceptors(m, ir); err != nil {
		return nil, err
	}
	var s webrtc.SettingEngine
	s.SetDTLSInsecureSkipHelloVerify(true) // saves a round trip
	s.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
	s.SetReceiveMTU(1600)
	if onlyDocker() { // inside a container that is the only way out
		s.SetIPFilter(nil)
	} else {
		s.SetIPFilter(func(ip net.IP) bool { return !dockerNet.Contains(ip) })
	}
	s.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4, webrtc.NetworkTypeUDP6, webrtc.NetworkTypeTCP4, webrtc.NetworkTypeTCP6})
	return webrtc.NewAPI(webrtc.WithMediaEngine(m), webrtc.WithInterceptorRegistry(ir), webrtc.WithSettingEngine(s)).
		NewPeerConnection(webrtc.Configuration{})
}

func onlyDocker() bool {
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.IsGlobalUnicast() && !dockerNet.Contains(n.IP) {
			return false
		}
	}
	return true
}

func (c *Client) openWebRTC(ctx context.Context, cam Camera) (*Stream, error) {
	pc, err := newPeer()
	if err != nil {
		return nil, err
	}
	s := newStream()
	s.Audio = &mp4.Audio{Opus: true, Rate: 48000, Channels: 2}
	fail := func(err error) (*Stream, error) { s.finish(err); _ = pc.Close(); return nil, err }

	pc.OnTrack(func(t *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		sound := t.Kind() == webrtc.RTPCodecTypeAudio
		if !sound {
			go func() { // ask for a full picture as soon as video is flowing
				_ = pc.WriteRTCP([]rtcp.Packet{&rtcp.PictureLossIndication{MediaSSRC: uint32(t.SSRC())}})
			}()
		}
		for {
			p, _, err := t.ReadRTP()
			if err != nil {
				return
			}
			s.push(sound, p)
		}
	})
	pc.OnConnectionStateChange(func(st webrtc.PeerConnectionState) {
		switch st {
		case webrtc.PeerConnectionStateFailed:
			s.finish(errors.New("the video connection to the camera failed"))
		case webrtc.PeerConnectionStateClosed:
			s.finish(errors.New("the camera hung up"))
		}
	})

	// Google requires exactly this order: audio, video, data channel.
	for _, kind := range []webrtc.RTPCodecType{webrtc.RTPCodecTypeAudio, webrtc.RTPCodecTypeVideo} {
		if _, err := pc.AddTransceiverFromKind(kind, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly}); err != nil {
			return fail(err)
		}
	}
	if _, err := pc.CreateDataChannel("data", nil); err != nil {
		return fail(err)
	}
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		return fail(err)
	}
	gathered := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(offer); err != nil {
		return fail(err)
	}
	select {
	case <-gathered:
	case <-time.After(5 * time.Second): // offer the addresses found so far
	case <-ctx.Done():
		return fail(ctx.Err())
	}

	var r struct {
		Answer  string `json:"answerSdp"`
		Session string `json:"mediaSessionId"`
	}
	if err := c.command(ctx, cam.ID, "GenerateWebRtcStream", map[string]any{"offerSdp": pc.LocalDescription().SDP}, &r); err != nil {
		return fail(err)
	}
	s.media = func() { _ = pc.Close() }
	s.keyframe = func() {
		for _, rc := range pc.GetReceivers() {
			if t := rc.Track(); t != nil && t.Kind() == webrtc.RTPCodecTypeVideo && t.SSRC() != 0 {
				_ = pc.WriteRTCP([]rtcp.Packet{&rtcp.PictureLossIndication{MediaSSRC: uint32(t.SSRC())}})
			}
		}
	}
	s.hangup = func(ctx context.Context) error {
		return c.command(ctx, cam.ID, "StopWebRtcStream", map[string]any{"mediaSessionId": r.Session}, nil)
	}
	s.extend = func(ctx context.Context) error {
		id, err := c.ExtendLive(ctx, cam, r.Session)
		if err == nil {
			r.Session = id
		}
		return err
	}
	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: r.Answer}); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

func (c *Client) openRTSP(ctx context.Context, cam Camera) (*Stream, error) {
	var r struct {
		URLs  map[string]string `json:"streamUrls"`
		Token string            `json:"streamExtensionToken"`
	}
	if err := c.command(ctx, cam.ID, "GenerateRtspStream", struct{}{}, &r); err != nil {
		return nil, err
	}
	s := newStream()
	s.hangup = func(ctx context.Context) error {
		return c.command(ctx, cam.ID, "StopRtspStream", map[string]any{"streamExtensionToken": r.Token}, nil)
	}
	s.extend = func(ctx context.Context) error {
		var n struct {
			Token string `json:"streamExtensionToken"`
		}
		err := c.command(ctx, cam.ID, "ExtendRtspStream", map[string]any{"streamExtensionToken": r.Token}, &n)
		if err == nil && n.Token != "" {
			r.Token = n.Token
		}
		return err
	}
	if !strings.HasPrefix(r.URLs["rtspUrl"], "rtsp") {
		s.Close()
		return nil, errors.New("Google returned no RTSP address")
	}
	if err := dialRTSP(ctx, r.URLs["rtspUrl"], s); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}
