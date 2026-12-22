package recorder

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"clipvault/internal/events"
	"clipvault/internal/store"
	"clipvault/internal/vault"
)

// From the camera into the database, leaving no file behind.
func TestIntoDatabase(t *testing.T) {
	ctx := context.Background()
	_, r, root := setup(t)
	db, err := store.Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	v := &vault.Vault{Store: db, Media: r.media, Broker: events.NewBroker(), Log: r.log, Incoming: root}
	r.opt.Saved = func(string) { v.Sweep(ctx) }
	path, err := r.Once(ctx, "Front Door", 4*time.Second) // a clip starts about a second after the request
	if err != nil {
		t.Fatal(err)
	}
	if left, _ := filepath.Glob(filepath.Join(root, "*", "*")); len(left) > 0 {
		t.Error("left behind:", left)
	}
	clips, err := db.Stored(ctx)
	if err != nil || len(clips) != 1 {
		t.Fatal(clips, err)
	}
	c := clips[0]
	if c.Device != "front_door" || c.Filename != filepath.Base(path) || c.Trigger() != "manual" || c.Duration < 2*time.Second || c.Thumb != store.InDatabase {
		t.Errorf("%+v", c)
	}
	f, _ := db.Open(ctx, c)
	out := filepath.Join(t.TempDir(), "x.mp4")
	b, err := io.ReadAll(f)
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(out, b, 0o600)
	if streams, secs := probe(t, out); secs < 2 {
		t.Error("not a playable clip", streams, secs)
	}
}
