// Package purge deletes clips, from disk and from the index: old ones by itself, or one that
// someone picked. It never touches clips marked to be kept.
package purge

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"clipvault/internal/events"
	"clipvault/internal/library"
	"clipvault/internal/store"
)

// ErrKept means the clip has to be unmarked before it can be deleted.
var ErrKept = errors.New("this clip is marked to be kept")

type Purger struct {
	dir    *library.Folder
	store  *store.Store
	broker *events.Broker
	min    time.Duration
	log    *slog.Logger
	mu     sync.Mutex // one purge at a time
}

func New(dir *library.Folder, st *store.Store, b *events.Broker, minAge time.Duration, log *slog.Logger) *Purger {
	return &Purger{dir: dir, store: st, broker: b, min: minAge, log: log}
}

type Result struct {
	DryRun     bool      `json:"dry_run"`
	Cutoff     time.Time `json:"cutoff"`
	Matched    int       `json:"matched"`
	Kept       int       `json:"kept"` // old enough, but marked to be kept
	Deleted    int       `json:"deleted"`
	FreedBytes int64     `json:"freed_bytes"`
	Errors     []string  `json:"errors,omitempty"`
}

// Run deletes every clip recorded more than olderThan ago.
func (p *Purger) Run(ctx context.Context, olderThan time.Duration, dryRun bool) (Result, error) {
	if olderThan < p.min {
		return Result{}, fmt.Errorf("refusing to purge clips younger than %s (asked for %s)", p.min, olderThan)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	away, err := p.away(ctx)
	if err != nil {
		return Result{}, err
	}

	res := Result{DryRun: dryRun, Cutoff: time.Now().Add(-olderThan)}
	clips, err := p.store.OlderThan(ctx, res.Cutoff)
	if err != nil {
		return res, err
	}
	res.Matched = len(clips)
	if res.Kept, err = p.store.KeptOlderThan(ctx, res.Cutoff); err != nil {
		return res, err
	}
	for _, c := range clips {
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		gone, err := dryRun, error(nil)
		if c.Blob == 0 && away != nil {
			gone = false
		} else if c.Blob == 0 && !p.inside(c.Path) {
			gone, err = false, errOutside(c.Path)
		} else if !dryRun {
			gone, err = p.delete(ctx, c)
		}
		if err != nil {
			res.Errors = append(res.Errors, err.Error())
		}
		if !gone {
			continue
		}
		res.Deleted++
		res.FreedBytes += c.Size
	}
	if away != nil {
		res.Errors = append(res.Errors, "clips that are separate files were skipped: "+away.Error())
	}
	if !dryRun && res.Deleted > 0 {
		p.broker.Publish(events.Event{Kind: events.Refresh})
	}
	p.log.Info("purge", "dry_run", dryRun, "cutoff", res.Cutoff.Format(time.RFC3339), "deleted", res.Deleted, "freed", res.FreedBytes, "errors", len(res.Errors))
	return res, nil
}

// away says why clips that are files can't be deleted now, if so: files that can't be seen would
// all count as deleted. When there are no other clips, that is a failure.
func (p *Purger) away(ctx context.Context) (away, err error) {
	if away = p.dir.Check(); away == nil {
		return nil, nil
	}
	stored, err := p.store.HasStored(ctx)
	if err != nil || !stored {
		return nil, errors.Join(err, away)
	}
	return away, nil
}

func errOutside(path string) error {
	return errors.New("skipped (outside recordings dir): " + path)
}

func (p *Purger) delete(ctx context.Context, c store.Clip) (bool, error) {
	gone, err := p.store.DeleteUnlessKept(ctx, c.ID, func() error {
		if c.Blob != 0 {
			return nil // the database clears it up
		}
		if err := os.Remove(c.Path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	})
	if gone && c.Thumb != "" && c.Thumb != store.InDatabase {
		os.Remove(c.Thumb)
	}
	return gone, err
}

// Shrink deletes the oldest clips until all of them together take up no more than limit. Clips
// that are kept, or younger than the minimum age, stay; over is how far above the limit that leaves it.
func (p *Purger) Shrink(ctx context.Context, limit int64) (deleted int, over int64, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	away, err := p.away(ctx)
	if err != nil {
		return 0, 0, err
	}
	defer func() {
		if deleted > 0 {
			p.broker.Publish(events.Event{Kind: events.Refresh})
			p.log.Info("made room", "limit", limit, "deleted", deleted)
		}
	}()
	t, err := p.store.Totals(ctx)
	if err != nil {
		return 0, 0, err
	}
	total := t.Bytes
	var errs []error
	for total > limit && len(errs) == 0 {
		clips, err := p.store.OldestUnkept(ctx, time.Now().Add(-p.min), 100)
		if err != nil {
			return deleted, total - limit, err
		}
		if len(clips) == 0 {
			break
		}
		for _, c := range clips {
			if total <= limit {
				break
			}
			gone, err := false, errOutside(c.Path)
			if c.Blob == 0 && away != nil {
				err = away
			} else if c.Blob != 0 || p.inside(c.Path) {
				gone, err = p.delete(ctx, c)
			}
			if err != nil {
				errs = append(errs, err)
			} else if gone {
				deleted++
				total -= c.Size
			}
		}
	}
	return deleted, max(total-limit, 0), errors.Join(errs...)
}

// Delete removes one clip that someone picked, however new it is. A clip that is already gone is
// not an error.
func (p *Purger) Delete(ctx context.Context, id int64) error {
	_, err := p.DeleteAll(ctx, []int64{id})
	return err
}

// DeleteAll does that for several clips. One that can't be deleted doesn't stop the others; the
// error says why for each such reason.
func (p *Purger) DeleteAll(ctx context.Context, ids []int64) (gone []int64, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var errs []error
	for _, id := range ids {
		if err := p.picked(ctx, id); err == nil {
			gone = append(gone, id)
		} else if !slices.ContainsFunc(errs, func(e error) bool { return e.Error() == err.Error() }) {
			errs = append(errs, err)
		}
	}
	if len(gone) > 0 {
		p.broker.Publish(events.Event{Kind: events.Removed, IDs: gone})
	}
	return gone, errors.Join(errs...)
}

func (p *Purger) picked(ctx context.Context, id int64) error {
	c, err := p.store.Get(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	} else if err != nil {
		return err
	}
	if c.Kept {
		return ErrKept
	}
	if c.Blob == 0 {
		if err := p.dir.Check(); err != nil {
			return err
		}
		if !p.inside(c.Path) {
			return errOutside(c.Path)
		}
	}
	gone, err := p.delete(ctx, c)
	if err != nil {
		return err
	}
	if !gone { // it was marked, or deleted, a moment ago
		if _, err := p.store.Get(ctx, id); err == nil {
			return ErrKept
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		return nil
	}
	p.log.Info("deleted clip", "path", c.Path)
	return nil
}

// inside guards against ever deleting a file outside the recordings folder.
func (p *Purger) inside(path string) bool {
	rel, err := filepath.Rel(p.dir.Path, path)
	return err == nil && rel != "." && !strings.HasPrefix(rel, "..") && !filepath.IsAbs(rel)
}
