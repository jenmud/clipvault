package recorder

import (
	"context"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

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

// Nest cameras start small, and may switch back once before they settle on their full size.
func TestSizeChange(t *testing.T) {
	pic := func(size, secs string) []byte {
		return ff(t, "-f", "lavfi", "-i", "testsrc2=s="+size+":r=15", "-t", secs, "-pix_fmt", "yuv420p", "-c:v", "libx264",
			"-profile:v", "baseline", "-preset", "ultrafast", "-g", "15", "-bsf:v", "h264_mp4toannexb", "-f", "h264", "-")
	}
	total := 0.0 // seconds saved by the last run
	run := func(t *testing.T, video []byte) []string {
		total = 0
		g, r, root := setup(t)
		g.h264, r.opt.Max = video, time.Minute
		if _, err := r.Once(context.Background(), "Front Door", 11*time.Second); err != nil {
			t.Fatal(err)
		}
		if left, _ := filepath.Glob(filepath.Join(root, "*", "*.part*")); len(left) > 0 {
			t.Error("left behind:", left)
		}
		clips, _ := filepath.Glob(filepath.Join(root, "*", "*.mp4"))
		var sizes []string
		for i, c := range clips {
			out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "v", "-show_entries", "frame=width,height", "-of", "csv=p=0", c).Output()
			if err != nil {
				t.Fatal(err)
			}
			all := strings.Fields(strings.ReplaceAll(string(out), ",\n", "\n"))
			if len(slices.Compact(slices.Clone(all))) != 1 {
				t.Errorf("%s has more than one picture size", c)
			}
			inSync(t, c)
			_, secs := probe(t, c)
			sizes = append(sizes, all[0])
			t.Log(filepath.Base(c), all[0], secs)
			total += secs
			if i == len(clips)-1 && secs < 3 {
				t.Errorf("the clip ended early, after %.1fs", secs)
			}
		}
		return sizes
	}
	small, blip, full := pic("640x360", "2"), pic("1280x720", "1"), pic("1280x720", "20")
	t.Run("short starts are replaced", func(t *testing.T) {
		if got := run(t, slices.Concat(small, blip, small, full)); !slices.Equal(got, []string{"1280,720"}) {
			t.Error(got)
		}
	})
	t.Run("nothing is lost once it is under way", func(t *testing.T) {
		shortStart = 1500 * time.Millisecond
		defer func() { shortStart = 10 * time.Second }()
		got := run(t, slices.Concat(pic("1280x720", "4"), pic("640x360", "1"), full))
		if !slices.Equal(got, []string{"1280,720", "640,360", "1280,720"}) || total < 9.3 {
			t.Errorf("%v, %.1fs of about 10", got, total)
		}
	})
	t.Run("a long one is kept", func(t *testing.T) {
		shortStart = time.Second / 2
		defer func() { shortStart = 10 * time.Second }()
		if got := run(t, slices.Concat(small, small, full)); !slices.Equal(got, []string{"640,360", "1280,720"}) {
			t.Error(got)
		}
	})
}
