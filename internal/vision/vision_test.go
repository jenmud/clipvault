package vision

import (
	"context"
	"log/slog"
	"math"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func person(x, y, score float64) *detection {
	return &detection{box: box{x, y, 0.1, 0.3}, kind: Person, label: "person", score: score}
}

func TestPeopleCrossing(t *testing.T) {
	var tr tracker
	for i := 0; i <= 32; i++ { // eight seconds at 4 a second
		s := float64(i) / 4
		dets := []*detection{person(0.05+0.1*s, 0.40, 0.9), person(0.85-0.1*s, 0.46, 0.8)}
		if i == 12 || i == 13 {
			dets = dets[:1] // one hides the other for a moment
		}
		if i > 20 {
			dets[0].score = 0.3 // blurred, but still there
		}
		tr.update(s, dets)
	}
	r := tr.finish()
	if r.People != 2 || len(r.Tracks) != 2 {
		t.Fatalf("%d people, %d tracks", r.People, len(r.Tracks))
	}
	for _, k := range r.Tracks {
		a, b := k.Points[0], k.Points[len(k.Points)-1]
		if math.Abs(b[1]-a[1]) < 0.6 || k.End() != 8*time.Second {
			t.Errorf("track lost or swapped: %v to %v", a, b)
		}
	}
}

func TestWhatDoesNotCount(t *testing.T) {
	var tr tracker
	for i := 0; i < 20; i++ {
		s, jitter := float64(i)/4, float64(i%2)*0.004
		dets := []*detection{
			{box: box{0.6 + jitter, 0.6, 0.3, 0.2}, kind: Vehicle, label: "car", score: 0.95},                            // parked
			{box: box{0.05 * s, 0.2, 0.15, 0.1}, kind: Vehicle, label: []string{"car", "truck", "car"}[i%3], score: 0.8}, // driving
			person(0.4+jitter, 0.3, 0.55), // a shrub
		}
		if i == 7 {
			dets = append(dets, person(0.9, 0.1, 0.9)) // a single glitch
		}
		tr.update(s, dets)
	}
	r := tr.finish()
	if len(r.Tracks) != 1 || r.Tracks[0].Label != "car" || r.People != 0 {
		t.Errorf("%+v", r)
	}
}

type queue struct {
	clips  []Clip
	seen   map[int64]Result
	failed []int64
}

func (q *queue) NextUnseen(context.Context) (Clip, bool, error) {
	if len(q.clips) == 0 {
		return Clip{}, false, nil
	}
	return q.clips[0], true, nil
}
func (q *queue) SaveSeen(_ context.Context, c Clip, r Result) error {
	q.seen[c.ID], q.clips = r, q.clips[1:]
	return nil
}
func (q *queue) SaveUnseeable(_ context.Context, c Clip) error {
	q.failed, q.clips = append(q.failed, c.ID), q.clips[1:]
	return nil
}

func TestWorkerSurvivesCrashes(t *testing.T) {
	q := &queue{seen: map[int64]Result{}, clips: []Clip{{ID: 1, Path: "kill -SEGV $$"}, {ID: 2, Path: "echo not json"},
		{ID: 3, Path: `echo '{"people":1,"tracks":[{"kind":"person","label":"person","points":[[0,0,0,1,1]]}]}'`}}}
	ctx, cancel := context.WithCancel(context.Background())
	var done []int64
	w := Worker{Queue: q, Log: slog.New(slog.DiscardHandler),
		Command: func(ctx context.Context, path string) *exec.Cmd { return exec.CommandContext(ctx, "sh", "-c", path) },
		Done: func(id int64) {
			if done = append(done, id); len(done) == 3 {
				cancel()
			}
		}}
	w.Run(ctx, nil)
	if len(q.failed) != 2 || q.seen[3].People != 1 {
		t.Errorf("failed %v, seen %v", q.failed, q.seen)
	}

	// Stopping half way leaves the clip for next time.
	q = &queue{seen: map[int64]Result{}, clips: []Clip{{ID: 4, Path: "exec sleep 30"}}}
	w.Queue = q
	ctx, cancel = context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	w.Run(ctx, nil)
	if len(q.clips) != 1 || time.Since(start) > 5*time.Second {
		t.Error("clip should still be waiting")
	}
}

func TestAnalyze(t *testing.T) {
	file := t.TempDir() + "/a.mp4"
	if err := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "testsrc2=s=960x1280:r=15", "-t", "1.5", file).Run(); err != nil {
		t.Skip("needs ffmpeg")
	}
	r, err := Analyze(context.Background(), "ffmpeg", file, 4, 1)
	if err != nil || r.Tracks == nil {
		t.Fatalf("%+v %v", r, err)
	}
	if _, err := Analyze(context.Background(), "ffmpeg", "/nope.mp4", 4, 1); err == nil || !strings.Contains(err.Error(), "nope.mp4") {
		t.Errorf("missing file: %v", err)
	}
}
