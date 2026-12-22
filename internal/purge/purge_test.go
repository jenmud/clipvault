package purge

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"clipvault/internal/events"
	"clipvault/internal/library"
	"clipvault/internal/store"
)

func TestPurge(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	st, err := store.Open(filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	add := func(name string, age time.Duration) string {
		p := filepath.Join(root, name)
		os.WriteFile(p, []byte("x"), 0o644)
		if _, err := st.Upsert(ctx, store.Clip{Path: p, Device: "cam", Filename: name, Size: 1, RecordedAt: time.Now().Add(-age), ModTime: time.Now()}); err != nil {
			t.Fatal(err)
		}
		return p
	}
	old := add("old.mp4", 20*24*time.Hour)
	fresh := add("fresh.mp4", time.Hour)
	outside := filepath.Join(t.TempDir(), "elsewhere.mp4")
	os.WriteFile(outside, []byte("x"), 0o644)
	st.Upsert(ctx, store.Clip{Path: outside, Device: "cam", Filename: "e", RecordedAt: time.Now().Add(-30 * 24 * time.Hour), ModTime: time.Now()})

	p := New(library.New(root, st.SomePaths), st, events.NewBroker(), 24*time.Hour, slog.New(slog.NewTextHandler(io.Discard, nil)))

	if _, err := p.Run(ctx, time.Hour, false); err == nil {
		t.Fatal("expected refusal below min retention")
	}
	res, err := p.Run(ctx, 14*24*time.Hour, true)
	if err != nil || res.Deleted != 1 {
		t.Fatalf("dry run: %+v %v", res, err)
	}
	if _, err := os.Stat(old); err != nil {
		t.Fatal("dry run deleted a file")
	}
	res, err = p.Run(ctx, 14*24*time.Hour, false)
	if err != nil || res.Deleted != 1 || len(res.Errors) != 1 {
		t.Fatalf("purge: %+v %v", res, err)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatal("old clip still on disk")
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Fatal("fresh clip was deleted")
	}
	if _, err := os.Stat(outside); err != nil {
		t.Fatal("file outside recordings dir was deleted")
	}
}

func TestKeptAndLimit(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	st, err := store.Open(filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ids, paths := map[string]int64{}, map[string]string{}
	add := func(name string, days int) {
		p := filepath.Join(root, name)
		os.WriteFile(p, make([]byte, 100), 0o644)
		id, err := st.Upsert(ctx, store.Clip{Path: p, Device: "cam", Filename: name, Size: 100, RecordedAt: time.Now().Add(-time.Duration(days) * 24 * time.Hour), ModTime: time.Now()})
		if err != nil {
			t.Fatal(err)
		}
		ids[name], paths[name] = id, p
	}
	left := func(want string) {
		t.Helper()
		got := ""
		for _, n := range []string{"a", "b", "c", "d", "e"} {
			_, onDisk := os.Stat(paths[n])
			_, inDB := st.Get(ctx, ids[n])
			if (onDisk == nil) != (inDB == nil) {
				t.Errorf("%s: disk %v, index %v", n, onDisk, inDB)
			}
			if onDisk == nil {
				got += n
			}
		}
		if got != want {
			t.Errorf("left %q, want %q", got, want)
		}
	}
	add("a", 40)
	add("b", 30)
	add("c", 10)
	add("d", 5)
	add("e", 0) // today
	for _, n := range []string{"a", "c"} {
		if err := st.SetKept(ctx, ids[n], true); err != nil {
			t.Fatal(err)
		}
	}
	// Indexing the file again must not lose the mark.
	if _, err := st.Upsert(ctx, store.Clip{Path: paths["a"], Device: "cam", Filename: "a", Size: 100, RecordedAt: time.Now().Add(-40 * 24 * time.Hour), ModTime: time.Now().Add(time.Second)}); err != nil {
		t.Fatal(err)
	}
	p := New(library.New(root, st.SomePaths), st, events.NewBroker(), 24*time.Hour, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if n, over, err := p.Shrink(ctx, 500); n != 0 || over != 0 || err != nil {
		t.Errorf("within the limit: %d %d %v", n, over, err)
	}
	r, err := p.Run(ctx, 14*24*time.Hour, false)
	if err != nil || r.Deleted != 1 || r.Kept != 1 {
		t.Errorf("%+v %v", r, err)
	}
	left("acde")
	if n, over, err := p.Shrink(ctx, 350); n != 1 || over != 0 || err != nil {
		t.Errorf("shrink: %d %d %v", n, over, err)
	}
	left("ace")
	if n, over, err := p.Shrink(ctx, 100); n != 0 || over != 200 || err != nil {
		t.Errorf("only kept and new ones left: %d %d %v", n, over, err)
	}
	left("ace")
	if gone, err := st.DeleteUnlessKept(ctx, ids["a"], func() error { t.Error("called for a kept clip"); return nil }); gone || err != nil {
		t.Error(gone, err)
	}

	// With the drive unplugged there is nothing to see, and nothing may be forgotten.
	st.SetKept(ctx, ids["a"], false)
	if err := os.Rename(root, root+"-away"); err != nil {
		t.Fatal(err)
	}
	os.Mkdir(root, 0o755) // the bare mount point
	if _, err := p.Run(ctx, 14*24*time.Hour, false); err == nil {
		t.Error("purged an unplugged drive")
	}
	if _, _, err := p.Shrink(ctx, 0); err == nil {
		t.Error("shrank an unplugged drive")
	}
	if _, err := st.Get(ctx, ids["a"]); err != nil {
		t.Error("clip forgotten", err)
	}
}

func TestDeleteOne(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	st, err := store.Open(filepath.Join(t.TempDir(), "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	add := func(p string) (int64, string) {
		os.WriteFile(p, []byte("x"), 0o644)
		thumb := filepath.Join(t.TempDir(), "thumb.jpg")
		os.WriteFile(thumb, []byte("x"), 0o644)
		id, err := st.Upsert(ctx, store.Clip{Path: p, Device: "cam", Filename: filepath.Base(p), Size: 1, RecordedAt: time.Now(), ModTime: time.Now(), Thumb: thumb})
		if err != nil {
			t.Fatal(err)
		}
		return id, thumb
	}
	there := func(p string) bool { _, err := os.Stat(p); return err == nil }
	b := events.NewBroker()
	ch, stop := b.Subscribe()
	defer stop()
	p := New(library.New(root, st.SomePaths), st, b, 24*time.Hour, slog.New(slog.NewTextHandler(io.Discard, nil)))

	path := filepath.Join(root, "new.mp4") // younger than the minimum age: that is for purges
	id, thumb := add(path)
	st.SetKept(ctx, id, true)
	if err := p.Delete(ctx, id); !errors.Is(err, ErrKept) || !there(path) {
		t.Error("kept clip:", err)
	}
	st.SetKept(ctx, id, false)
	if err := p.Delete(ctx, id); err != nil || there(path) || there(thumb) {
		t.Error("not deleted:", err)
	}
	if _, err := st.Get(ctx, id); !errors.Is(err, store.ErrNotFound) {
		t.Error("still listed:", err)
	}
	if len(ch) != 1 {
		t.Fatalf("%d events", len(ch))
	}
	if e := <-ch; e.Kind != events.Removed || len(e.IDs) != 1 || e.IDs[0] != id {
		t.Errorf("event %+v", e)
	}
	if err := p.Delete(ctx, id); err != nil {
		t.Error("already gone:", err)
	}

	outside := filepath.Join(t.TempDir(), "elsewhere.mp4")
	id, _ = add(outside)
	if err := p.Delete(ctx, id); err == nil || !there(outside) {
		t.Error("deleted outside the recordings folder")
	}
	st.DeleteID(ctx, id) // seeing it on disk would vouch for the folder

	id, _ = add(filepath.Join(root, "away.mp4"))
	if err := os.Rename(root, root+"-away"); err != nil {
		t.Fatal(err)
	}
	os.Mkdir(root, 0o755) // the bare mount point
	if err := p.Delete(ctx, id); err == nil {
		t.Error("deleted from an unplugged drive")
	}
	if _, err := st.Get(ctx, id); err != nil {
		t.Error("clip forgotten:", err)
	}
}
