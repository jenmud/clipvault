package scanner

import (
	"testing"
	"time"
)

func TestParse(t *testing.T) {
	mod := time.Date(2026, 1, 2, 3, 4, 5, 0, time.Local)
	cases := []struct {
		rel, device string
		at          time.Time
	}{
		{"front_door/20261221-103000.mp4", "front_door", time.Date(2026, 12, 21, 10, 30, 0, 0, time.Local)},
		{"front_door/2026-12-21_10-30-00.mp4", "front_door", time.Date(2026, 12, 21, 10, 30, 0, 0, time.Local)},
		{"2026-12-20/backyard/clip_103000.mp4", "backyard", mod},
		{"camera.back_door_20261221_103000.mp4", "camera.back_door", time.Date(2026, 12, 21, 10, 30, 0, 0, time.Local)},
		{"garage-1766312400.mp4", "garage", time.Unix(1766312400, 0)},
		{"random.mp4", "unsorted", mod},
	}
	for _, c := range cases {
		d, at := Parse(c.rel, mod)
		if d != c.device || !at.Equal(c.at) {
			t.Errorf("Parse(%q) = %q, %v; want %q, %v", c.rel, d, at, c.device, c.at)
		}
	}
}

func TestIsVideo(t *testing.T) {
	for p, want := range map[string]bool{"a.mp4": true, "a.MP4": true, ".a.mp4": false, "a.mp4.part": false, "a.jpg": false} {
		if IsVideo(p) != want {
			t.Errorf("IsVideo(%q) != %v", p, want)
		}
	}
}
