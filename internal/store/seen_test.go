package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"clipvault/internal/vision"
)

func result(people int, face bool) vision.Result {
	r := vision.Result{People: people}
	for i := 0; i < people; i++ {
		t := vision.Track{Kind: vision.Person, Label: "person", Score: 0.9, Points: []vision.Point{{1, .1, .1, .2, .5}, {2, .2, .1, .2, .5}}}
		if face {
			t.Face, t.FaceAt = []byte("jpeg"), 1.5
		}
		r.Tracks = append(r.Tracks, t)
	}
	return r
}

func TestSeen(t *testing.T) {
	ctx := context.Background()
	file := filepath.Join(t.TempDir(), "old.db")

	// A database from before clips were analysed.
	old, err := sql.Open("sqlite3", "file:"+file)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.Exec(schema); err != nil {
		t.Fatal(err)
	}
	if _, err := old.Exec(`INSERT INTO clips (path, device, filename, size, recorded_at, mod_time, indexed_at) VALUES ('/r/cam/old.mp4','cam','old.mp4',1,1000,1000,1)`); err != nil {
		t.Fatal(err)
	}
	old.Close()
	for i := 0; i < 2; i++ { // opening twice must be harmless
		s, err := Open(file)
		if err != nil {
			t.Fatal(err)
		}
		s.Close()
	}
	s, _ := Open(file)
	defer s.Close()

	put := func(name string, at int64) {
		if _, err := s.Upsert(ctx, Clip{Path: "/r/cam/" + name, Device: "cam", Filename: name, Size: 1, RecordedAt: time.UnixMilli(at), ModTime: time.UnixMilli(at)}); err != nil {
			t.Fatal(err)
		}
	}
	next := func(want string) vision.Clip {
		t.Helper()
		c, ok, err := s.NextUnseen(ctx)
		if err != nil || ok != (want != "") || (ok && filepath.Base(c.Path) != want) {
			t.Fatalf("next: %+v %v %v, want %q", c, ok, err, want)
		}
		return c
	}
	tracks := func() (n int) {
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM tracks`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	put("new.mp4", 5000)
	c := next("new.mp4") // newest first
	if err := s.SaveSeen(ctx, c, result(2, true)); err != nil {
		t.Fatal(err)
	}
	o := next("old.mp4")
	if err := s.SaveUnseeable(ctx, o); err != nil {
		t.Fatal(err)
	}
	next("")

	if d, _ := s.Devices(ctx, Faces); len(d) != 1 || d[0].Count != 1 {
		t.Errorf("faces: %+v", d)
	}
	if d, _ := s.Devices(ctx, Animals); len(d) != 0 {
		t.Errorf("animals: %+v", d)
	}
	if l, _ := s.ClipsByDevice(ctx, People, "cam", Cursor{}, 10); len(l) != 1 || l[0].Seen.People != 2 || !People.Matches(l[0]) {
		t.Errorf("people: %+v", l)
	}
	if ParseFilter("1; DROP TABLE clips") != Everything || Filter("x > 0 OR 1").where() != "1" {
		t.Error("filters must come from the fixed list")
	}
	ts, err := s.Tracks(ctx, c.ID)
	if err != nil || len(ts) != 2 || !ts[0].HasFace || ts[0].FaceAt != 1500*time.Millisecond || string(ts[0].Points) != "[[1,0.1,0.1,0.2,0.5],[2,0.2,0.1,0.2,0.5]]" {
		t.Errorf("tracks: %+v %v", ts, err)
	}
	if b, err := s.Face(ctx, ts[0].ID); err != nil || string(b) != "jpeg" {
		t.Errorf("face: %q %v", b, err)
	}

	if err := s.SaveSeen(ctx, c, result(1, false)); err != nil {
		t.Fatal(err)
	}
	if ts, _ := s.Tracks(ctx, c.ID); len(ts) != 1 || ts[0].HasFace {
		t.Errorf("someone facing away has no face to show: %+v", ts)
	}

	// Replacing the file starts over; a late result for the old file is dropped.
	put("new.mp4", 6000)
	if tracks() != 0 {
		t.Error("old tracks kept after the clip changed")
	}
	if err := s.SaveSeen(ctx, c, result(1, true)); err != nil || tracks() != 0 {
		t.Errorf("stale result saved: %v", err)
	}
	c = next("new.mp4")
	if err := s.SaveSeen(ctx, c, result(1, true)); err != nil || tracks() != 1 {
		t.Fatal("not saved")
	}

	// A better search goes through finished clips once more, but only once.
	for i, want := range []int64{1, 0} {
		if n, err := s.LookAgain(ctx, "next"); err != nil || n != want {
			t.Errorf("look again %d: %d %v", i, n, err)
		}
	}
	if c, _ := s.Get(ctx, c.ID); tracks() != 1 || !c.Seen.Done() || !c.Seen.Waiting() {
		t.Errorf("what was found before should stay until the new search is done: %+v", c.Seen)
	}
	if err := s.SaveSeen(ctx, next("new.mp4"), result(1, true)); err != nil || tracks() != 1 {
		t.Fatal("not searched again")
	}

	// However a clip goes, its faces go with it.
	if err := s.DeleteID(ctx, c.ID); err != nil || tracks() != 0 {
		t.Errorf("faces outlived the clip: %v", err)
	}
	if err := s.SaveSeen(ctx, c, result(1, true)); err != nil || tracks() != 0 {
		t.Errorf("faces saved for a deleted clip: %v", err)
	}
}
