// Package scanner indexes recordings into the store and watches the folder for changes.
package scanner

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"

	"clipvault/internal/events"
	"clipvault/internal/library"
	"clipvault/internal/media"
	"clipvault/internal/store"
)

var videoExt = map[string]bool{".mp4": true, ".m4v": true, ".mov": true, ".webm": true, ".mkv": true}

type Scanner struct {
	dir    *library.Folder
	root   string
	store  *store.Store
	media  *media.Tools
	broker *events.Broker
	settle time.Duration
	log    *slog.Logger

	mu      sync.Mutex
	pending map[string]pend
}

type pend struct {
	last time.Time
	size int64
}

func New(dir *library.Folder, st *store.Store, m *media.Tools, b *events.Broker, settle time.Duration, log *slog.Logger) *Scanner {
	return &Scanner{dir: dir, root: dir.Path, store: st, media: m, broker: b, settle: settle, log: log, pending: map[string]pend{}}
}

func IsVideo(path string) bool {
	base := filepath.Base(path)
	if strings.HasPrefix(base, ".") || strings.HasSuffix(base, ".part") || strings.HasSuffix(base, ".tmp") {
		return false
	}
	return videoExt[strings.ToLower(filepath.Ext(base))]
}

// Scan walks the whole tree, indexes new/changed files and drops rows for files that vanished.
func (s *Scanner) Scan(ctx context.Context) error {
	if err := s.dir.Check(); err != nil {
		return err
	}
	start := time.Now()
	seen := map[string]bool{}
	var added []int64
	err := filepath.WalkDir(s.root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			s.log.Warn("walk", "path", p, "err", err)
			if d != nil && d.IsDir() && p != s.root {
				return fs.SkipDir
			}
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if d.IsDir() || !IsVideo(p) {
			return nil
		}
		seen[p] = true
		info, err := d.Info()
		if err != nil {
			return nil
		}
		// Skip files still being written (touched within the settle window); the watcher will catch them.
		if time.Since(info.ModTime()) < s.settle {
			s.touch(p, info.Size())
			return nil
		}
		id, isNew, err := s.index(ctx, p, info)
		if err != nil {
			s.log.Warn("index", "path", p, "err", err)
		} else if isNew {
			added = append(added, id)
		}
		return nil
	})
	if err != nil {
		return err
	}

	// Reconcile: anything in the DB that is no longer on disk, if the disk is still there.
	if err := s.dir.Check(); err != nil {
		return err
	}
	paths, err := s.store.Paths(ctx)
	if err != nil {
		return err
	}
	var removed []int64
	for _, p := range paths {
		if seen[p] {
			continue
		}
		if _, err := os.Stat(p); errors.Is(err, fs.ErrNotExist) {
			gone, _ := s.store.DeleteByPath(ctx, p)
			for _, c := range gone {
				removed = append(removed, c.ID)
				if c.Thumb != "" {
					os.Remove(c.Thumb)
				}
			}
		}
	}
	if len(added) > 0 || len(removed) > 0 {
		s.broker.Publish(events.Event{Kind: events.Refresh})
	}
	s.log.Info("scan complete", "new", len(added), "removed", len(removed), "took", time.Since(start).Round(time.Millisecond))
	return nil
}

// index stores one file. isNew is false when the file was already indexed unchanged.
func (s *Scanner) index(ctx context.Context, p string, info fs.FileInfo) (id int64, isNew bool, err error) {
	size, mod, ok, err := s.store.Fingerprint(ctx, p)
	if err != nil {
		return 0, false, err
	}
	if ok && size == info.Size() && mod.UnixMilli() == info.ModTime().UnixMilli() {
		return 0, false, nil
	}
	rel, _ := filepath.Rel(s.root, p)
	if c, err := s.store.ByPath(ctx, store.KeyPrefix+filepath.ToSlash(rel)); err == nil && c.Size == info.Size() {
		return 0, false, nil // it was imported into the database: don't show it twice
	}
	device, at := Parse(rel, info.ModTime())
	c := store.Clip{
		Path: p, Device: device, Filename: filepath.Base(p), Size: info.Size(),
		RecordedAt: at, ModTime: info.ModTime(),
	}
	c.Duration = s.media.Duration(ctx, p)
	c.Thumb = s.media.Thumbnail(ctx, p, c.Duration)
	id, err = s.store.Upsert(ctx, c)
	return id, !ok, err
}

// Watch follows the folder with fsnotify until ctx is cancelled. rescan > 0 also runs periodic full scans.
func (s *Scanner) Watch(ctx context.Context, rescan time.Duration) error {
	w, err := fsnotify.NewWatcher()
	if err != nil {
		return err
	}
	defer w.Close()
	if err := s.addTree(w, s.root); err != nil {
		return err
	}

	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	look := time.NewTicker(15 * time.Second)
	defer look.Stop()
	there := s.dir.Check() == nil
	var rescanC <-chan time.Time
	if rescan > 0 {
		rt := time.NewTicker(rescan)
		defer rt.Stop()
		rescanC = rt.C
	}

	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-w.Errors:
			s.log.Warn("watcher", "err", err)
		case ev := <-w.Events:
			s.handle(ctx, w, ev)
		case <-tick.C:
			s.flush(ctx)
		case <-look.C:
			was := there
			if there = s.dir.Check() == nil; there == was {
				continue
			}
			if there {
				// Watches don't survive a drive being unplugged.
				s.log.Info("the recordings folder is back")
				_ = s.addTree(w, s.root)
				if err := s.Scan(ctx); err != nil && ctx.Err() == nil {
					s.log.Warn("rescan", "err", err)
				}
			}
		case <-rescanC:
			if s.dir.Check() != nil {
				continue // the health check reports it
			}
			_ = s.addTree(w, s.root)
			if err := s.Scan(ctx); err != nil && ctx.Err() == nil {
				s.log.Warn("rescan", "err", err)
			}
		}
	}
}

func (s *Scanner) handle(ctx context.Context, w *fsnotify.Watcher, ev fsnotify.Event) {
	switch {
	case ev.Has(fsnotify.Create):
		if st, err := os.Stat(ev.Name); err == nil && st.IsDir() {
			// New camera/day folder: watch it and pick up anything already inside.
			_ = s.addTree(w, ev.Name)
			_ = filepath.WalkDir(ev.Name, func(p string, d fs.DirEntry, err error) error {
				if err == nil && !d.IsDir() && IsVideo(p) {
					if info, err := d.Info(); err == nil {
						s.touch(p, info.Size())
					}
				}
				return nil
			})
			return
		}
		fallthrough
	case ev.Has(fsnotify.Write), ev.Has(fsnotify.Chmod):
		if IsVideo(ev.Name) {
			if st, err := os.Stat(ev.Name); err == nil {
				s.touch(ev.Name, st.Size())
			}
		}
	case ev.Has(fsnotify.Remove), ev.Has(fsnotify.Rename):
		s.mu.Lock()
		delete(s.pending, ev.Name)
		s.mu.Unlock()
		if ev.Name == s.root || s.dir.Check() != nil {
			return // the drive went away, not the clips
		}
		if _, err := os.Lstat(ev.Name); err == nil {
			return // replaced: the Create event that follows deals with it
		}
		gone, err := s.store.DeleteByPath(ctx, ev.Name)
		if err != nil || len(gone) == 0 {
			return
		}
		ids := make([]int64, 0, len(gone))
		for _, c := range gone {
			ids = append(ids, c.ID)
			if c.Thumb != "" {
				os.Remove(c.Thumb)
			}
		}
		s.broker.Publish(events.Event{Kind: events.Removed, IDs: ids})
	}
}

func (s *Scanner) touch(p string, size int64) {
	s.mu.Lock()
	s.pending[p] = pend{last: time.Now(), size: size}
	s.mu.Unlock()
}

// flush indexes files that have been quiet (same size, no events) for the settle period.
func (s *Scanner) flush(ctx context.Context) {
	now := time.Now()
	var ready []string
	s.mu.Lock()
	for p, pd := range s.pending {
		if now.Sub(pd.last) < s.settle {
			continue
		}
		st, err := os.Stat(p)
		if err != nil {
			delete(s.pending, p)
			continue
		}
		if st.Size() != pd.size || st.Size() == 0 {
			s.pending[p] = pend{last: now, size: st.Size()} // still growing
			continue
		}
		delete(s.pending, p)
		ready = append(ready, p)
	}
	s.mu.Unlock()

	var added []int64
	for _, p := range ready {
		info, err := os.Stat(p)
		if err != nil {
			continue
		}
		id, isNew, err := s.index(ctx, p, info)
		if err != nil {
			s.log.Warn("index", "path", p, "err", err)
			continue
		}
		if isNew {
			s.log.Info("new clip", "path", p)
			added = append(added, id)
		}
	}
	if len(added) > 0 {
		s.broker.Publish(events.Event{Kind: events.Added, IDs: added})
	}
}

func (s *Scanner) addTree(w *fsnotify.Watcher, root string) error {
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if err := w.Add(p); err != nil {
				s.log.Warn("watch", "dir", p, "err", err)
			}
		}
		return nil
	})
}

var (
	// 20261221-103000, 2026-12-21_10-30-00, 2026-12-21T10:30:00, 20261221103000 ...
	stampRe = regexp.MustCompile(`(\d{4})[-_.]?(\d{2})[-_.]?(\d{2})[T _\-.]?(\d{2})[-_:.]?(\d{2})[-_:.]?(\d{2})`)
	epochRe = regexp.MustCompile(`(?:^|\D)(1[6-9]\d{8})(?:\D|$)`)
	dateDir = regexp.MustCompile(`^\d{4}([-_.]?\d{2}){0,2}$|^\d+$`)
	trimSep = "_-. "
)

// Parse works out the device and recording time from a path relative to the recordings root.
//
//	front_door/20261221-103000.mp4        -> "front_door", 2026-12-21 10:30:00
//	2026-12-21/backyard/clip_103000.mp4   -> "backyard" (date folders are skipped)
//	camera.back_door_20261221_103000.mp4  -> "camera.back_door"
//	random.mp4                            -> "Unsorted", file mtime
func Parse(rel string, mod time.Time) (device string, at time.Time) {
	rel = filepath.ToSlash(rel)
	parts := strings.Split(rel, "/")
	file := parts[len(parts)-1]
	stem := strings.TrimSuffix(file, filepath.Ext(file))

	for _, dir := range parts[:len(parts)-1] {
		if !dateDir.MatchString(dir) {
			device = dir
			break
		}
	}

	at = mod
	if t, loc, ok := parseStamp(stem); ok {
		at = t
		if device == "" {
			device = strings.Trim(stem[:loc], trimSep)
		}
	} else if t, ok := parseStamp2(rel); ok {
		at = t // timestamp encoded in folder names
	}
	if device == "" {
		device = "unsorted"
	}
	return device, at
}

func parseStamp(s string) (time.Time, int, bool) {
	if m := stampRe.FindStringSubmatchIndex(s); m != nil {
		g := func(i int) string { return s[m[2*i]:m[2*i+1]] }
		t, err := time.ParseInLocation("20060102150405", g(1)+g(2)+g(3)+g(4)+g(5)+g(6), time.Local)
		if err == nil && t.Year() > 2000 {
			return t, m[0], true
		}
	}
	if m := epochRe.FindStringSubmatchIndex(s); m != nil {
		n, _ := strconv.ParseInt(s[m[2]:m[3]], 10, 64)
		return time.Unix(n, 0), m[2], true
	}
	return time.Time{}, 0, false
}

func parseStamp2(rel string) (time.Time, bool) {
	t, _, ok := parseStamp(strings.ReplaceAll(rel, "/", "_"))
	return t, ok
}
