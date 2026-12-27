package recorder

import (
	"path/filepath"
	"testing"
	"time"
)

func clips(root string) int {
	m, _ := filepath.Glob(filepath.Join(root, "front_door", "*.mp4"))
	return len(m)
}

// Off until it is switched on. Off or on, cameras are listed and events are heard.
func TestSwitch(t *testing.T) {
	g, r, root := setup(t)
	if New(Options{}, nil, nil, r.broker, r.log).Status().On {
		t.Error("recording is on by default")
	}
	r.SetRecording(false)
	start(t, r)
	g.event("front", time.Now(), person)
	eventually(t, "the event is heard", 5*time.Second, func() bool { return !r.Status().Heard["front_door"].IsZero() })
	time.Sleep(300 * time.Millisecond)
	if st := r.Status(); st.State != Listening || st.On || st.Cameras != 3 {
		t.Errorf("while off: %+v", st)
	}
	if len(r.LiveCameras()) == 0 {
		t.Error("nothing to watch live while off")
	}

	r.SetRecording(true)
	g.event("front", time.Now(), person)
	eventually(t, "recording", 5*time.Second, func() bool { return r.Status().State == Recording })
	time.Sleep(time.Second)
	r.SetRecording(false) // finishes the clip, but nothing extends it or starts another
	g.event("front", time.Now(), person)
	eventually(t, "saved", 15*time.Second, func() bool { return r.Status().State == Listening })
	g.event("front", time.Now(), person)
	time.Sleep(time.Second)
	if n := clips(root); n != 1 || r.Status().State != Listening {
		t.Errorf("%d clips, %s", n, r.Status().State)
	}
	probe(t, one(t, filepath.Join(root, "front_door", "*")))
}

// Streams only stay open for an early start while recording is on, or until the clip that uses one is done.
func TestSwitchPreroll(t *testing.T) {
	quickly(t, time.Minute, 5*time.Second)
	g, r, root := setup(t)
	r.opt.Preroll, r.opt.PrerollCameras = 2*time.Second, []string{"front door"}
	r.SetRecording(false)
	start(t, r)
	count := func() (opened, stopped int) {
		g.mu.Lock()
		defer g.mu.Unlock()
		return len(g.opened), len(g.stopped)
	}
	time.Sleep(1500 * time.Millisecond)
	if n, _ := count(); n != 0 {
		t.Error("a stream was opened while off")
	}
	r.SetRecording(true)
	eventually(t, "stream", 5*time.Second, func() bool { n, _ := count(); return n == 1 })
	time.Sleep(4 * time.Second)
	g.event("front", time.Now(), person)
	eventually(t, "recording", 5*time.Second, func() bool { return r.Status().State == Recording })
	r.SetRecording(false)
	eventually(t, "saved", 15*time.Second, func() bool { return clips(root) == 1 })
	if _, secs := probe(t, one(t, filepath.Join(root, "front_door", "*"))); secs < 4.5 {
		t.Errorf("the clip was cut off at %.1fs", secs)
	}
	eventually(t, "stream closed", 5*time.Second, func() bool { _, n := count(); return n == 1 })
}
