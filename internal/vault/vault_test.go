package vault

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"clipvault/internal/events"
	"clipvault/internal/library"
	"clipvault/internal/media"
	"clipvault/internal/purge"
	"clipvault/internal/scanner"
	"clipvault/internal/store"
	"clipvault/internal/vision"
)

type kit struct {
	*Vault
	t          *testing.T
	base, root string
	log        *slog.Logger
}

func setup(t *testing.T) kit {
	base := t.TempDir()
	st, err := store.Open(filepath.Join(base, "clipvault.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if err := st.UseForClips(context.Background()); err != nil {
		t.Fatal(err)
	}
	m, _ := media.New(filepath.Join(base, "thumbs"), "")
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	return kit{&Vault{Store: st, Media: m, Broker: events.NewBroker(), Log: log, Incoming: filepath.Join(base, "incoming")}, t, base, filepath.Join(base, "rec"), log}
}

func (k kit) file(root, name string, size int) (string, []byte) {
	b := make([]byte, size)
	rand.Read(b)
	p := filepath.Join(root, name)
	os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, b, 0o644); err != nil {
		k.t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	os.Chtimes(p, old, old)
	return p, b
}

func (k kit) read(id int64) []byte {
	k.t.Helper()
	c, err := k.Store.Get(context.Background(), id)
	if err != nil {
		k.t.Fatal(err)
	}
	f, err := k.Store.Open(context.Background(), c)
	if err != nil {
		k.t.Fatal(err)
	}
	b, err := io.ReadAll(f)
	if err != nil {
		k.t.Fatal(err)
	}
	return b
}

func gone(p string) bool { _, err := os.Stat(p); return os.IsNotExist(err) }

func TestAddPlayAndLook(t *testing.T) {
	ctx, k := context.Background(), setup(t)
	for _, size := range []int{1, 1 << 20, 1<<20 + 1, 4 << 20, 9<<20 + 12345} { // around the piece and batch edges
		name := time.Unix(int64(1700000000+size), 0).Format("front_door/20060102-150405") + "_person.mp4"
		p, want := k.file(k.root, name, size)
		id, added, err := k.Add(ctx, k.root, p, false)
		if err != nil || !added || !bytes.Equal(k.read(id), want) {
			t.Fatal(size, added, err)
		}
		c, _ := k.Store.Get(ctx, id)
		if c.Device != "front_door" || c.Trigger() != "person" || c.Size != int64(size) || gone(p) {
			t.Errorf("%+v", c)
		}
		// Seeking, the way a browser does.
		for _, r := range []struct{ from, to int }{{0, 0}, {size / 2, size - 1}, {max(size-10, 0), size - 1}, {min(1<<20-1, size-1), min(1<<20, size-1)}} {
			w, q := httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil)
			q.Header.Set("Range", "bytes="+itoa(r.from)+"-"+itoa(r.to))
			http.ServeContent(w, q, "x.mp4", c.ModTime, k.Store.OpenBlob(ctx, c.Blob, c.Size))
			if w.Code != 206 || !bytes.Equal(w.Body.Bytes(), want[r.from:r.to+1]) {
				t.Errorf("size %d range %v: %d, %d bytes", size, r, w.Code, w.Body.Len())
			}
		}
		path, done, err := k.Local(ctx, vision.Clip{ID: id})
		if got, _ := os.ReadFile(path); err != nil || !bytes.Equal(got, want) {
			t.Error("local copy", err)
		}
		if done(); !gone(path) {
			t.Error("local copy left behind")
		}
	}
}

func TestDeleteStored(t *testing.T) {
	ctx, k := context.Background(), setup(t)
	p, _ := k.file(k.root, "front_door/20261201-100000.mp4", 3<<20)
	id, _, err := k.Add(ctx, k.root, p, true)
	if err != nil {
		t.Fatal(err)
	}
	c, _ := k.Store.Get(ctx, id)
	os.RemoveAll(k.root) // clips in the database don't need the folder
	if err := purge.New(library.New(k.root, k.Store.SomePaths), k.Store, k.Broker, time.Hour, k.log).Delete(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := k.Store.Get(ctx, id); !errors.Is(err, store.ErrNotFound) {
		t.Error("still listed:", err)
	}
	if err := k.Store.Tidy(ctx); err != nil { // the server does this every minute
		t.Fatal(err)
	}
	if b, _ := io.ReadAll(k.Store.OpenBlob(ctx, c.Blob, c.Size)); len(b) > 0 {
		t.Errorf("%d bytes of video left", len(b))
	}
}

func itoa(n int) string { return string(appendInt(nil, n)) }
func appendInt(b []byte, n int) []byte {
	if n >= 10 {
		b = appendInt(b, n/10)
	}
	return append(b, byte('0'+n%10))
}

func TestImportKeepsEverything(t *testing.T) {
	ctx, k := context.Background(), setup(t)
	a, want := k.file(k.root, "front_door/20261201-100000.mp4", 3<<20)
	b, _ := k.file(k.root, "backyard/20261202-100000.mp4", 1000)
	dir := library.New(k.root, k.Store.SomePaths)
	scan := scanner.New(dir, k.Store, k.Media, k.Broker, time.Second, k.log)
	if err := scan.Scan(ctx); err != nil {
		t.Fatal(err)
	}
	was, err := k.Store.ByPath(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	k.Store.SetKept(ctx, was.ID, true)
	k.Store.SaveSeen(ctx, vision.Clip{ID: was.ID, ModTime: was.ModTime}, vision.Result{People: 2, Tracks: []vision.Track{{Kind: vision.Person, Points: []vision.Point{{}}, Face: []byte("face")}}})

	run := func(move bool) (added, there int) {
		t.Helper()
		err := k.Import(ctx, k.root, move, func(p string, a bool, err error) {
			if err != nil {
				t.Error(p, err)
			} else if a {
				added++
			} else {
				there++
			}
		})
		if err != nil {
			t.Error(err)
		}
		return
	}
	if n, m := run(false); n != 2 || m != 0 || gone(a) {
		t.Error("copy", n, m)
	}
	c, err := k.Store.Get(ctx, was.ID)
	if err != nil || !c.Kept || c.Seen.People != 2 || c.Blob == 0 || !bytes.Equal(k.read(c.ID), want) {
		t.Errorf("%+v %v", c, err)
	}
	if tr, _ := k.Store.Tracks(ctx, c.ID); len(tr) != 1 || !tr[0].HasFace {
		t.Error("what was found is lost")
	}
	if err := scan.Scan(ctx); err != nil { // after switching back to files
		t.Error(err)
	}
	if tot, _ := k.Store.Totals(ctx); tot.Clips != 2 {
		t.Error("shown twice:", tot.Clips)
	}
	if n, m := run(true); n != 0 || m != 2 || !gone(a) || !gone(b) {
		t.Error("move", n, m)
	}
	if n, _ := k.Store.HasFiles(ctx); n != 0 {
		t.Error("still files:", n)
	}

	// The same name with other contents is another clip.
	k.file(k.root, "front_door/20261201-100000.mp4", 3<<20)
	if n, m := run(true); n != 1 || m != 0 {
		t.Error("same name", n, m)
	}

	out := filepath.Join(k.base, "out")
	n := 0
	for range 2 {
		if err := k.Export(ctx, out, func(p string, a bool, err error) {
			if err != nil {
				t.Error(p, err)
			}
			if a {
				n++
			}
		}); err != nil {
			t.Fatal(err)
		}
	}
	got, _ := os.ReadFile(filepath.Join(out, "front_door/20261201-100000.mp4"))
	if n != 3 || !bytes.Equal(got, want) {
		t.Error("export", n)
	}

	bak := filepath.Join(k.base, "copy.db")
	if err := k.Store.Backup(ctx, bak); err != nil {
		t.Fatal(err)
	}
	if k.Store.Backup(ctx, bak) == nil {
		t.Error("overwrote a backup")
	}
	if st, _ := os.Stat(bak); st.Mode().Perm() != 0o600 {
		t.Error("backup readable by others")
	}
	st2, err := store.Open(bak)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	k2 := k
	k2.Vault = &Vault{Store: st2}
	if c, _ := st2.Get(ctx, was.ID); !c.Kept || !bytes.Equal(k2.read(was.ID), want) {
		t.Error("backup is not the same")
	}
	if left, _ := filepath.Glob(filepath.Join(k.base, ".copy*")); len(left) > 0 {
		t.Error(left)
	}
}

func TestPurgeGivesSpaceBack(t *testing.T) {
	ctx, k := context.Background(), setup(t)
	var ids []int64
	for i := range 10 {
		p, _ := k.file(k.root, "cam/202601"+itoa(i+10)+"-100000.mp4", 20<<20)
		id, _, err := k.Add(ctx, k.root, p, true)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	k.Store.SetKept(ctx, ids[0], true)
	last := k.read(ids[9])
	// The recordings folder no longer exists, and that is fine.
	os.RemoveAll(k.root)
	dir := library.New(k.root, k.Store.SomePaths)
	dir.Unused = func() bool { n, err := k.Store.HasFiles(ctx); return err == nil && n == 0 }
	p := purge.New(dir, k.Store, k.Broker, time.Hour, k.log)
	if n, over, err := p.Shrink(ctx, 40<<20); n != 8 || over != 0 || err != nil {
		t.Fatal(n, over, err)
	}
	if err := k.Store.Tidy(ctx); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(k.read(ids[9]), last) || len(k.read(ids[0])) != 20<<20 {
		t.Error("the wrong thing was erased")
	}
	r, err := p.Run(ctx, 24*time.Hour, false)
	if err != nil || r.Deleted != 1 || r.Kept != 1 || len(r.Errors) != 0 {
		t.Errorf("%+v %v", r, err)
	}
	k.Store.Close()
	if st, _ := os.Stat(filepath.Join(k.base, "clipvault.db")); st.Size() > (40+64+2)<<20 { // two clips and the reserve; it was 200
		t.Errorf("the file is still %d MB", st.Size()>>20)
	}
}

func TestInterrupted(t *testing.T) {
	k := setup(t)
	p, want := k.file(k.Incoming, "cam/20260101-100000_person.mp4", 12<<20)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := k.Add(ctx, k.Incoming, p, true); err == nil || gone(p) {
		t.Fatal("the original must stay when saving fails", err)
	}
	r := &failing{after: 6 << 20}
	if _, _, err := k.Store.SaveBlob(context.Background(), r); err == nil {
		t.Fatal("no error")
	}
	if err := k.Store.Tidy(context.Background()); err != nil {
		t.Fatal(err)
	}
	k.Sweep(context.Background()) // the next try
	c, err := k.Store.ByPath(context.Background(), "db:cam/20260101-100000_person.mp4")
	if err != nil || !gone(p) || !bytes.Equal(k.read(c.ID), want) {
		t.Error(err)
	}
}

type failing struct{ after int }

func (f *failing) Read(p []byte) (int, error) {
	if f.after <= 0 {
		return 0, io.ErrClosedPipe
	}
	n := min(len(p), f.after)
	f.after -= n
	return n, nil
}
