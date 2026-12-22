package scanner

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"clipvault/internal/events"
	"clipvault/internal/library"
	"clipvault/internal/media"
	"clipvault/internal/store"
)

func TestUnpluggedDrive(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	base := t.TempDir()
	root := filepath.Join(base, "rec")
	os.MkdirAll(filepath.Join(root, "front_door"), 0o755)
	old := time.Now().Add(-time.Hour)
	put := func(name string) string {
		p := filepath.Join(root, "front_door", name)
		os.WriteFile(p, []byte("x"), 0o644)
		os.Chtimes(p, old, old)
		return p
	}
	put("20261201-100000.mp4")
	gone := put("20261202-100000.mp4")
	st, err := store.Open(filepath.Join(base, "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	m, _ := media.New(filepath.Join(base, "thumbs"), "")
	dir := library.New(root, st.SomePaths)
	s := New(dir, st, m, events.NewBroker(), 100*time.Millisecond, slog.New(slog.NewTextHandler(io.Discard, nil)))
	count := func() int {
		tot, err := st.Totals(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return tot.Clips
	}
	if err := s.Scan(ctx); err != nil || count() != 2 {
		t.Fatal(err, count())
	}
	clips, _ := st.OldestUnkept(ctx, time.Now(), 1)
	st.SetKept(ctx, clips[0].ID, true)
	done := make(chan struct{})
	go func() { defer close(done); s.Watch(ctx, 0) }()
	defer func() { cancel(); <-done }()
	time.Sleep(300 * time.Millisecond)

	// The drive goes: missing, then an empty mount point.
	away := filepath.Join(base, "away")
	os.Rename(root, away)
	time.Sleep(300 * time.Millisecond)
	if s.Scan(ctx) == nil || count() != 2 {
		t.Error("missing folder: clips forgotten")
	}
	os.Mkdir(root, 0o755)
	if s.Scan(ctx) == nil || count() != 2 || dir.Check() == nil {
		t.Error("empty mount point: clips forgotten")
	}
	os.Remove(root)
	os.Rename(away, root)
	if err := s.Scan(ctx); err != nil || count() != 2 {
		t.Error("back again:", err, count())
	}
	if c, _ := st.Get(ctx, clips[0].ID); !c.Kept {
		t.Error("the mark was lost")
	}

	// A clip that really is deleted still goes.
	os.Remove(gone)
	if err := s.Scan(ctx); err != nil || count() != 1 {
		t.Error("deleted clip still listed", err, count())
	}
}

func TestMarkerForExistingLibrary(t *testing.T) {
	root := t.TempDir()
	known := []string{filepath.Join(root, "gone.mp4"), filepath.Join(root, "here.mp4")}
	dir := library.New(root, func() ([]string, error) { return known, nil })
	if dir.Check() == nil {
		t.Error("accepted a folder with none of the clips")
	}
	os.WriteFile(known[1], nil, 0o644)
	if err := dir.Check(); err != nil {
		t.Error(err)
	}
	os.Remove(known[1]) // emptied later, but the marker is there now
	if err := dir.Check(); err != nil {
		t.Error(err)
	}
}
