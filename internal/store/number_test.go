package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

// A page left open knows clips by number, so a number must never come to mean another clip.
func TestNumbersAreNotReused(t *testing.T) {
	ctx := context.Background()
	file := filepath.Join(t.TempDir(), "a.db")
	s, err := Open(file)
	if err != nil {
		t.Fatal(err)
	}
	put := func(path string) int64 {
		t.Helper()
		id, err := s.Upsert(ctx, Clip{Path: path, Device: "cam", Filename: "a.mp4", Size: 1, RecordedAt: time.Now(), ModTime: time.Now()})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	a, b := put("/r/a"), put("/r/b")
	if a != 1 || b != 2 || put("/r/a") != a {
		t.Fatalf("numbers %d %d", a, b)
	}
	for _, id := range []int64{b, a} { // the highest first, so the lower one must not lower the mark
		if err := s.DeleteID(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	s.Close()
	if s, err = Open(file); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if c := put("/r/c"); c != 3 {
		t.Errorf("clip 3 got number %d", c)
	}
}
