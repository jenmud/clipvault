package recorder

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"clipvault/internal/nest"
)

func quickly(t *testing.T, life, late time.Duration) {
	a, b, c, d, e := streamLife, lateEvent, renewSpare, shortStart, keyEvery
	t.Cleanup(func() { streamLife, lateEvent, renewSpare, shortStart, keyEvery = a, b, c, d, e })
	streamLife, lateEvent, renewSpare, shortStart, keyEvery = life, late, time.Second, time.Second, time.Second
}

// startOf reads when a clip began from its name.
func startOf(t *testing.T, path string) time.Time {
	t.Helper()
	at, err := time.ParseInLocation("20060102-150405", filepath.Base(path)[:15], time.Local)
	if err != nil {
		t.Fatal(err)
	}
	return at
}

func start(t *testing.T, r *Recorder) (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.Run(ctx); close(done) }()
	stop = func() { cancel(); <-done }
	t.Cleanup(stop)
	eventually(t, "listening", 5*time.Second, func() bool { return r.Status().State == Listening })
	return stop
}

// An event that arrives two seconds late still gets the three seconds before it.
func TestPreroll(t *testing.T) {
	quickly(t, time.Minute, 5*time.Second)
	g, r, root := setup(t)
	r.opt.Preroll, r.opt.PrerollCameras, r.opt.Max = 3*time.Second, []string{"front door"}, 30*time.Second
	stop := start(t, r)
	time.Sleep(9 * time.Second)

	at := time.Now().Add(-2 * time.Second)
	g.event("front", at, person)
	eventually(t, "recording", 3*time.Second, func() bool { return r.Status().State == Recording })
	eventually(t, "saved", 15*time.Second, func() bool { return r.Status().State == Listening })
	clip := one(t, filepath.Join(root, "front_door", "*"))
	_, secs := probe(t, clip)
	inSync(t, clip)
	if early := at.Sub(startOf(t, clip)); early < 3*time.Second || early > 6*time.Second {
		t.Errorf("starts %s before the event", early)
	}
	if secs < 8.5 || secs > 11.5 { // 3 before, 2 late, 4 after, and up to a second to a full picture
		t.Errorf("%.1fs long", secs)
	}
	g.mu.Lock()
	if len(g.opened) != 1 || len(g.stopped) != 0 {
		t.Errorf("one stream should have stayed open: opened %v, stopped %v", g.opened, g.stopped)
	}
	g.mu.Unlock()
	stop()
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.stopped) != 1 {
		t.Error("the stream was not released")
	}
}

// Streams are extended where Google allows it.
func TestPrerollExtends(t *testing.T) {
	quickly(t, 8*time.Second, time.Second)
	g, r, _ := setup(t)
	r.opt.Preroll, r.opt.PrerollCameras = time.Second, []string{"Front Door"}
	start(t, r)
	time.Sleep(14 * time.Second)
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.extends < 2 || len(g.opened) != 1 {
		t.Errorf("extended %d times, opened %v", g.extends, g.opened)
	}
}

// Where it doesn't, a new stream takes over, also in the middle of a clip and without a gap.
func TestPrerollReplaces(t *testing.T) {
	quickly(t, 10*time.Second, time.Second)
	g, r, root := setup(t)
	g.refuse = true
	r.opt.Preroll, r.opt.PrerollCameras, r.opt.Length, r.opt.Max = 2*time.Second, []string{"Front Door"}, 9*time.Second, 30*time.Second
	start(t, r)
	time.Sleep(6 * time.Second)
	at := time.Now()
	g.event("front", at, person)
	eventually(t, "recording", 3*time.Second, func() bool { return r.Status().State == Recording })
	eventually(t, "saved", 20*time.Second, func() bool { return r.Status().State == Listening })
	clips, _ := filepath.Glob(filepath.Join(root, "front_door", "*.mp4"))
	slices.Sort(clips)
	if len(clips) != 2 {
		t.Fatal("want the clip to go on in a second one:", clips)
	}
	_, a := probe(t, clips[0])
	_, b := probe(t, clips[1])
	if gap := startOf(t, clips[1]).Sub(startOf(t, clips[0])).Seconds() - a; gap > 1 {
		t.Errorf("%.1fs are missing in between", gap)
	}
	if a+b < 10.5 || a+b > 15 {
		t.Errorf("%.1fs + %.1fs", a, b)
	}
	if early := at.Sub(startOf(t, clips[0])); early < 2*time.Second {
		t.Errorf("starts %s before the event", early)
	}
}

// Something that happens while a clip is being saved gets a clip of its own.
func TestEventWhileSaving(t *testing.T) {
	g, r, root := setup(t)
	r.opt.Length = 2 * time.Second
	first := true
	r.opt.Saved = func(string) {
		if first {
			first = false
			g.event("front", time.Now(), motion)
			time.Sleep(1500 * time.Millisecond)
		}
	}
	start(t, r)
	g.event("front", time.Now(), person)
	eventually(t, "second clip", 20*time.Second, func() bool {
		m, _ := filepath.Glob(filepath.Join(root, "front_door", "*.mp4"))
		return len(m) == 2 && strings.Contains(m[0], "person") && strings.Contains(m[1], "motion")
	})
}

func TestWantsPreroll(t *testing.T) {
	c := camera{Camera: nest.Camera{Name: "Front door camera"}, dir: "front_door_camera"}
	for name, want := range map[string]bool{"all": true, "front door camera": true, "front_door_camera": true, "Front": false} {
		if got := (Options{Preroll: time.Second, PrerollCameras: []string{name}}).wantsPreroll(c); got != want {
			t.Errorf("%s: %v", name, got)
		}
	}
	if (Options{PrerollCameras: []string{"all"}}).wantsPreroll(c) {
		t.Error("off means off")
	}
}
