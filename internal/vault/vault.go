// Package vault moves clips into the database, and back out as ordinary files.
package vault

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"clipvault/internal/events"
	"clipvault/internal/media"
	"clipvault/internal/scanner"
	"clipvault/internal/store"
	"clipvault/internal/vision"
)

type Vault struct {
	Store  *store.Store
	Media  *media.Tools
	Broker *events.Broker
	Log    *slog.Logger
	// Incoming holds recordings for the moment between the camera and the database, and copies
	// of clips while they are being searched.
	Incoming string

	mu sync.Mutex
}

// Add copies one video into the database. root is the folder that its camera is read from. With
// move, the original is deleted once the copy has been checked and is safely on the disk.
func (v *Vault) Add(ctx context.Context, root, path string, move bool) (id int64, added bool, err error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	path, err = filepath.Abs(path)
	if err != nil {
		return 0, false, err
	}
	f, err := os.Open(path)
	if err != nil {
		return 0, false, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return 0, false, err
	}
	if st.Size() == 0 {
		return 0, false, errors.New("the file is empty")
	}
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return 0, false, err
	}

	was, err := v.Store.ByPath(ctx, path) // already listed as a separate file?
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return 0, false, err
	}
	key, old, err := v.key(ctx, filepath.ToSlash(rel), f, st.Size())
	if err != nil {
		return 0, false, err
	}
	if old.ID != 0 { // in there already
		if was.ID != 0 {
			if was.Kept {
				if err := v.Store.SetKept(ctx, old.ID, true); err != nil {
					return 0, false, err
				}
			}
			if err := v.Store.DeleteID(ctx, was.ID); err != nil {
				return 0, false, err
			}
			removeThumb(was)
		}
		return old.ID, false, v.finish(path, st, move)
	}

	c := was
	var thumb []byte
	if was.ID == 0 {
		c.Device, c.RecordedAt = scanner.Parse(rel, st.ModTime())
		c.Filename, c.ModTime = filepath.Base(path), st.ModTime()
		c.Duration = v.Media.Duration(ctx, path)
	}
	if t := v.Media.Thumbnail(ctx, path, c.Duration); t != "" {
		if thumb, err = os.ReadFile(t); err != nil {
			thumb = nil
		}
		defer func() {
			if added || was.ID == 0 { // else the clip is still a file, and needs it
				os.Remove(t)
			}
		}()
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return 0, false, err
	}
	c.Path = key
	if c.Blob, c.Size, err = v.Store.SaveBlob(ctx, f); err != nil {
		return 0, false, err
	}
	if id, err = v.Store.AddStored(ctx, c, thumb, was.ID); err != nil {
		v.Store.DropBlob(c.Blob)
		return 0, false, err
	}
	if err := v.finish(path, st, move); err != nil {
		return id, true, err
	}
	v.Broker.Publish(events.Event{Kind: events.Added, IDs: []int64{id}})
	return id, true, nil
}

// key picks the clip's name in the database. If this very video is there already, old is it.
func (v *Vault) key(ctx context.Context, rel string, f io.ReadSeeker, size int64) (key string, old store.Clip, err error) {
	ext := filepath.Ext(rel)
	var sum []byte
	for n := 1; ; n++ {
		key = store.KeyPrefix + rel
		if n > 1 {
			key = fmt.Sprintf("%s%s-%d%s", store.KeyPrefix, strings.TrimSuffix(rel, ext), n, ext)
		}
		c, err := v.Store.ByPath(ctx, key)
		if errors.Is(err, store.ErrNotFound) {
			return key, store.Clip{}, nil
		} else if err != nil {
			return "", c, err
		}
		if c.Size != size {
			continue
		}
		if sum == nil {
			h := sha256.New()
			if _, err := f.Seek(0, io.SeekStart); err != nil {
				return "", c, err
			}
			if _, err := io.Copy(h, f); err != nil {
				return "", c, err
			}
			sum = h.Sum(nil)
		}
		have, err := v.Store.Sum(ctx, c.Blob)
		if err != nil {
			return "", c, err
		}
		if bytes.Equal(have, sum) {
			return key, c, nil
		}
	}
}

// finish removes the original, unless it changed while it was being copied.
func (v *Vault) finish(path string, st fs.FileInfo, move bool) error {
	if !move {
		return nil
	}
	now, err := os.Stat(path)
	if err != nil {
		return err
	}
	if now.Size() != st.Size() || !now.ModTime().Equal(st.ModTime()) {
		return fmt.Errorf("%s changed while it was being copied, so it was left in place", path)
	}
	return os.Remove(path)
}

func removeThumb(c store.Clip) {
	if c.Thumb != "" && c.Thumb != store.InDatabase {
		os.Remove(c.Thumb)
	}
}

// Import brings in every video under a folder, oldest name first.
func (v *Vault) Import(ctx context.Context, root string, move bool, tell func(path string, added bool, err error)) error {
	root, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if p == root {
				return err
			}
			tell(p, false, err)
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if d.IsDir() || !scanner.IsVideo(p) {
			return nil
		}
		if st, err := d.Info(); err == nil && time.Since(st.ModTime()) < 10*time.Second {
			tell(p, false, errors.New("it was written to just now, so it may not be complete: import again later"))
			return nil
		}
		_, added, err := v.Add(ctx, root, p, move)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		tell(p, added, err)
		return nil
	})
}

// Sweep stores the recordings that are waiting. One that fails stays for the next time.
func (v *Vault) Sweep(ctx context.Context) {
	files, _ := filepath.Glob(filepath.Join(v.Incoming, "*", "*.mp4"))
	for _, p := range files {
		if ctx.Err() != nil {
			return
		}
		if _, _, err := v.Add(ctx, v.Incoming, p, true); err != nil && !errors.Is(err, fs.ErrNotExist) {
			v.Log.Error("could not put a clip in the database; it is safe and will be tried again", "path", p, "err", err)
		}
	}
}

// Clean removes copies left behind by a crash. Only the server may call it, before it starts work.
func (v *Vault) Clean() {
	old, _ := filepath.Glob(filepath.Join(v.Incoming, "look-*"))
	for _, p := range old {
		os.Remove(p)
	}
}

// Run keeps the database tidy and stores anything left waiting, until ctx ends.
func (v *Vault) Run(ctx context.Context) {
	for ctx.Err() == nil {
		v.Sweep(ctx)
		if err := v.Store.Tidy(ctx); err != nil && ctx.Err() == nil {
			v.Log.Warn("tidying the database", "err", err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(time.Minute):
		}
	}
}

// Local gives a program that needs a real file one to work on. Call done afterwards.
func (v *Vault) Local(ctx context.Context, vc vision.Clip) (path string, done func(), err error) {
	c, err := v.Store.Get(ctx, vc.ID)
	if err != nil {
		return "", nil, err
	}
	if c.Blob == 0 {
		return c.Path, func() {}, nil
	}
	if err := os.MkdirAll(v.Incoming, 0o700); err != nil {
		return "", nil, err
	}
	f, err := os.CreateTemp(v.Incoming, "look-*"+filepath.Ext(c.Filename))
	if err != nil {
		return "", nil, err
	}
	done = func() { os.Remove(f.Name()) }
	_, err = io.Copy(f, v.Store.OpenBlob(ctx, c.Blob, c.Size))
	if err = errors.Join(err, f.Close()); err != nil {
		done()
		return "", nil, err
	}
	return f.Name(), done, nil
}

// Export writes the clips in the database to a folder as ordinary files. Ones already there are skipped.
func (v *Vault) Export(ctx context.Context, to string, tell func(path string, added bool, err error)) error {
	clips, err := v.Store.Stored(ctx)
	if err != nil {
		return err
	}
	for _, c := range clips {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		rel := filepath.FromSlash(strings.TrimPrefix(c.Path, store.KeyPrefix))
		if !filepath.IsLocal(rel) {
			tell(rel, false, errors.New("not a name that can be written"))
			continue
		}
		out := filepath.Join(to, rel)
		if st, err := os.Stat(out); err == nil {
			if st.Size() != c.Size {
				err = errors.New("a different file is in the way")
			}
			tell(out, false, err)
			continue
		}
		err := v.write(ctx, c, out)
		tell(out, err == nil, err)
	}
	return nil
}

func (v *Vault) write(ctx context.Context, c store.Clip, out string) error {
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		return err
	}
	tmp := out + ".part"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, v.Store.OpenBlob(ctx, c.Blob, c.Size))
	if err = errors.Join(err, f.Sync(), f.Close()); err == nil {
		if err = os.Chtimes(tmp, c.ModTime, c.ModTime); err == nil {
			err = os.Rename(tmp, out)
		}
	}
	if err != nil {
		os.Remove(tmp)
	}
	return err
}
