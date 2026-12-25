package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestWatched(t *testing.T) {
	ctx := context.Background()
	s, err := Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	add := func(name string) int64 {
		id, err := s.Upsert(ctx, Clip{Path: "/r/" + name, Device: "cam", Filename: name, RecordedAt: time.Now(), ModTime: time.Now()})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	count := func(user string) int {
		t.Helper()
		news, err := s.News(ctx, user, Everything)
		if err != nil {
			t.Fatal(err)
		}
		if len(news) == 0 {
			return 0
		}
		return news[0].Count
	}
	a := add("a.mp4")
	add("b.mp4")
	for _, u := range []string{"ann", "bob"} {
		if err := s.AddUser(ctx, User{Name: u, Hash: "x", Admin: true}); err != nil {
			t.Fatal(err)
		}
	}
	if first, err := s.SetWatched(ctx, "ann", a); err != nil || !first {
		t.Fatal(first, err)
	}
	if first, err := s.SetWatched(ctx, "ann", a); err != nil || first {
		t.Fatal("watched twice", first, err)
	}
	if first, err := s.SetWatched(ctx, "ann", 99); err != nil || first {
		t.Fatal("no such clip", first, err)
	}
	if count("ann") != 1 || count("bob") != 2 {
		t.Errorf("ann has %d new, bob %d; want 1 and 2", count("ann"), count("bob"))
	}
	if err := s.SetAllWatched(ctx, "bob"); err != nil || count("bob") != 0 {
		t.Error("bob has new clips left", err)
	}
	// Nothing is left behind by a deleted clip or user.
	if err := s.DeleteID(ctx, a); err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveUser(ctx, "bob"); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM watched`).Scan(&n); err != nil || n != 0 {
		t.Errorf("%d lines left: %v", n, err)
	}
}
