package recorder

import (
	"testing"

	"clipvault/internal/mp4"
	"clipvault/internal/rtpmedia"
)

// A picture size must hold for a while before a clip starts, and a change after that is reported.
func TestSizeGate(t *testing.T) {
	const tick = mp4.VideoRate / 30 // one picture at 30 fps
	small := func(n uint32) rtpmedia.Frame {
		return rtpmedia.Frame{Time: n * tick, SPS: []byte{1}, PPS: []byte{9}}
	}
	full := func(n uint32) rtpmedia.Frame {
		return rtpmedia.Frame{Time: n * tick, SPS: []byte{2}, PPS: []byte{9}}
	}
	var g sizeGate

	for n := uint32(0); n < 40; n++ { // the camera's small start-up picture, 1.3 seconds
		g.see(small(n))
	}
	if !g.ready() {
		t.Fatal("the small size held for over a second but is not ready")
	}
	if !g.see(full(40)) {
		t.Fatal("a new size was not reported as a change")
	}
	if g.ready() {
		t.Fatal("the new size is ready straight after it appears")
	}
	for n := uint32(41); n <= 40+15; n++ { // half a second more
		g.see(full(n))
	}
	if !g.ready() {
		t.Fatal("the new size is not ready after half a second")
	}
	if g.see(full(60)) {
		t.Fatal("the same size was reported as a change")
	}
}
