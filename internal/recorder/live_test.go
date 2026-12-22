package recorder

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/pion/webrtc/v4"
)

func TestLiveView(t *testing.T) {
	ctx := context.Background()
	g, r, _ := setup(t)
	if err := r.refreshCameras(ctx); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, c := range r.LiveCameras() {
		if c.OK {
			got = append(got, c.Key)
		}
	}
	if len(r.LiveCameras()) != 3 || strings.Join(got, " ") != "back_door front_door" {
		t.Error(r.LiveCameras())
	}
	if _, _, err := r.StartLive(ctx, "backyard", "x"); !errors.Is(err, ErrNoCamera) {
		t.Error("RTSP camera:", err)
	}

	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	for _, k := range []webrtc.RTPCodecType{webrtc.RTPCodecTypeAudio, webrtc.RTPCodecTypeVideo} {
		pc.AddTransceiverFromKind(k, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly})
	}
	pc.CreateDataChannel("data", nil)
	offer, _ := pc.CreateOffer(nil)
	pc.SetLocalDescription(offer)
	answer, session, err := r.StartLive(ctx, "front_door", offer.SDP)
	if err != nil {
		t.Fatal(err)
	}
	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: answer}); err != nil {
		t.Error("answer:", err)
	}
	if s, err := r.ExtendLive(ctx, "front_door", session); err != nil || s != session {
		t.Error("extend:", s, err)
	}
	if err := r.StopLive(ctx, "front_door", session); err != nil {
		t.Error(err)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if session == "" || g.opened[session] != "front" || g.stopped[session] != "front" {
		t.Errorf("session %q: opened %v, stopped %v", session, g.opened, g.stopped)
	}
}
