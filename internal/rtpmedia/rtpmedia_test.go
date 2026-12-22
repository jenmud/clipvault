package rtpmedia

import (
	"bytes"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/rtp/codecs"

	"clipvault/internal/mp4"
)

type sent struct {
	p  *rtp.Packet
	at time.Time
}

// video encodes a test picture and splits it into RTP packets at 15 frames a second.
func video(t *testing.T, size, profile string, extra ...string) []sent {
	t.Helper()
	args := append([]string{"-v", "error", "-f", "lavfi", "-i", "testsrc2=s=" + size + ":r=15", "-t", "6", "-c:v", "libx264", "-pix_fmt", "yuv420p",
		"-profile:v", profile, "-preset", "veryfast", "-bf", "0", "-g", "15"}, extra...)
	raw, err := exec.Command("ffmpeg", append(args, "-bsf:v", "h264_metadata=aud=insert", "-f", "h264", "-")...).Output()
	if err != nil {
		t.Skip("needs ffmpeg with libx264")
	}
	var out []sent
	seq, now := uint16(65400), time.Now() // wraps around early on
	ts := uint32(0xffff0000)
	aud := []byte{0, 0, 0, 1, 9}
	for _, frame := range bytes.Split(raw, aud)[1:] {
		pay := (&codecs.H264Payloader{}).Payload(1200, append([]byte{0, 0, 0, 1, 9}, frame...))
		for i, b := range pay {
			out = append(out, sent{&rtp.Packet{Header: rtp.Header{SequenceNumber: seq, Timestamp: ts, Marker: i == len(pay)-1}, Payload: b}, now})
			seq++
		}
		ts += 6000
		now = now.Add(time.Second / 15)
	}
	return out
}

func save(t *testing.T, in []sent) (frames int, path string) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "out.mp4")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	r, h := Reorder{MaxWait: 300 * time.Millisecond}, H264{}
	var w *mp4.Writer
	first := uint32(0)
	for _, s := range in {
		r.Push(s.p, s.at, func(p *rtp.Packet, gap bool) {
			h.Push(p, gap, func(fr Frame) {
				if w == nil {
					if !fr.Key {
						t.Fatal("first frame is not a keyframe")
					}
					w, first = mp4.NewWriter(f, h.SPS, h.PPS, nil), fr.Time
				}
				frames++
				if err := w.Video(uint64(fr.Time-first), fr.Key, fr.Data); err != nil {
					t.Fatal(err)
				}
			})
		})
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return frames, path
}

func check(t *testing.T, path, size string, frames int) {
	t.Helper()
	if out, err := exec.Command("ffmpeg", "-v", "error", "-xerror", "-err_detect", "explode", "-i", path, "-f", "null", "-").CombinedOutput(); err != nil || len(out) > 0 {
		t.Errorf("does not decode cleanly: %v %s", err, out)
	}
	b, _ := exec.Command("ffprobe", "-v", "error", "-count_frames", "-show_entries", "stream=width,height,nb_read_frames", "-of", "csv=p=0", path).Output()
	if got, want := strings.TrimSpace(string(b)), strings.Replace(size, "x", ",", 1)+","+fmt.Sprint(frames); got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}

func TestSizesAndProfiles(t *testing.T) {
	for _, c := range []struct{ size, profile string }{
		{"1920x1080", "high"}, {"640x480", "baseline"}, {"960x1280", "main"}, {"1600x1202", "high"},
	} {
		n, path := save(t, video(t, c.size, c.profile))
		if n != 90 {
			t.Errorf("%v: %d frames", c, n)
		}
		check(t, path, c.size, 90)
	}
	n, path := save(t, video(t, "1280x720", "main", "-x264-params", "slices=4"))
	check(t, path, "1280x720", n)
}

func TestReorderedAndRepeatedPackets(t *testing.T) {
	in := video(t, "1280x720", "main")
	rnd := rand.New(rand.NewSource(1))
	for i := 1; i+4 < len(in); i += 4 { // the very first packet sets the starting point
		rnd.Shuffle(4, func(a, b int) { in[i+a].p, in[i+b].p = in[i+b].p, in[i+a].p })
	}
	for i := 10; i < len(in); i += 50 {
		in = append(in[:i], append([]sent{in[i-3]}, in[i:]...)...)
	}
	n, path := save(t, in)
	if n != 90 {
		t.Errorf("%d frames of 90", n)
	}
	check(t, path, "1280x720", 90)
}

func TestLostPackets(t *testing.T) {
	for seed := int64(0); seed < 20; seed++ {
		in := video(t, "640x480", "baseline")
		rnd := rand.New(rand.NewSource(seed))
		var kept []sent
		for i, s := range in {
			if i == 0 || rnd.Intn(150) != 0 {
				kept = append(kept, s)
			}
		}
		n, path := save(t, kept)
		if n < 20 || n >= 90 {
			t.Errorf("seed %d: %d frames", seed, n)
		}
		check(t, path, "640x480", n) // what is left is always clean
	}
}

func TestJunkDoesNotCrash(t *testing.T) {
	rnd := rand.New(rand.NewSource(1))
	var r Reorder
	var h H264
	for i := 0; i < 200000; i++ {
		b := make([]byte, rnd.Intn(12))
		rnd.Read(b)
		p := &rtp.Packet{Header: rtp.Header{SequenceNumber: uint16(rnd.Intn(65536)), Timestamp: uint32(i / 3), Marker: rnd.Intn(3) == 0}, Payload: b}
		r.Push(p, time.Unix(0, int64(i)*1e6), func(p *rtp.Packet, gap bool) { h.Push(p, gap, func(Frame) {}) })
		AAC(p, func(uint32, []byte) {})
		if w := mp4.NewWriter(&bytes.Buffer{}, b, b, nil); len(b) > 0 {
			_ = w.Video(0, true, b)
			_ = w.Close()
		}
	}
}
