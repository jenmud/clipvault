package ghome

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	every    = 2 * time.Minute
	settled  = time.Minute         // an event that ended this recently may still grow
	lookBack = 24 * time.Hour      // at least this far, for clips that Google has late
	farthest = 30 * 24 * time.Hour // after being off for long
	longest  = 10 * time.Minute    // of one clip
	attempts = 5                   // at one clip
	shortest = time.Hour           // period to ask for

	accountKey = "google_account"
	doneKey    = "google_clips"
)

// Settings is where the sign-in and the list of clips that were fetched are kept.
type Settings interface {
	Setting(ctx context.Context, key string) (string, error)
	SetSetting(ctx context.Context, key, value string) error
}

func Load(ctx context.Context, s Settings) (Account, error) {
	var a Account
	v, err := s.Setting(ctx, accountKey)
	if err == nil && v != "" {
		err = json.Unmarshal([]byte(v), &a)
	}
	return a, err
}

// Save keeps a sign-in; an empty one forgets it.
func Save(ctx context.Context, s Settings, a Account) error {
	if a.Token == "" {
		return s.SetSetting(ctx, accountKey, "")
	}
	b, err := json.Marshal(a)
	if err != nil {
		return err
	}
	return s.SetSetting(ctx, accountKey, string(b))
}

// Sync copies Google's clips into the recordings folder. It does nothing until there is a sign-in.
type Sync struct {
	Settings Settings
	Root     string
	Folder   func(camera string) string
	Check    func() error // whether Root can be written to; may be nil
	Saved    func()       // after new clips; may be nil
	Log      *slog.Logger
	New      func(Account) *Client

	client *Client
	failed map[string]int
	reach  map[string]reach

	mu      sync.Mutex
	problem string
}

// reach is how far back Google answers for a camera. That may change, so look again now and then.
type reach struct {
	back  time.Duration
	until time.Time
}

// done is what was fetched. Clips that were deleted here must not come back.
type done struct {
	Checked time.Time          `json:"checked"` // everything before this was seen
	Clips   map[string][]int64 `json:"clips"`   // per camera, when they start
}

// Problem says why nothing is being fetched, or is empty.
func (s *Sync) Problem() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.problem
}

func (s *Sync) Run(ctx context.Context) {
	for {
		wait := every
		err := s.Once(ctx)
		if ctx.Err() != nil {
			return
		}
		s.mu.Lock()
		s.problem = ""
		if err != nil {
			s.problem = err.Error()
		}
		s.mu.Unlock()
		if err != nil {
			s.Log.Warn("Google's clips", "err", err)
			wait = 10 * time.Minute // don't knock on Google's door all day
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// Once fetches what is new.
func (s *Sync) Once(ctx context.Context) error {
	a, err := Load(ctx, s.Settings)
	if err != nil || a.Token == "" {
		return err
	}
	if s.Check != nil {
		if s.Check() != nil {
			return nil // the drive is away, which is reported already
		}
	}
	if s.client == nil || s.client.Account != a {
		s.client, s.failed, s.reach = s.New(a), map[string]int{}, map[string]reach{}
	}
	cams, err := s.client.Cameras(ctx)
	if err != nil {
		return err
	}
	if len(cams) == 0 {
		return errors.New("this Google account sees no Nest cameras: is it a member of your home in Google Home?")
	}

	d := done{}
	v, err := s.Settings.Setting(ctx, doneKey)
	if err != nil {
		return err
	}
	if v != "" {
		if err := json.Unmarshal([]byte(v), &d); err != nil {
			return err
		}
	}
	if d.Clips == nil {
		d.Clips = map[string][]int64{}
	}
	now := time.Now()
	from := now.Add(-lookBack)
	if t := d.Checked.Add(-lookBack); !d.Checked.IsZero() && t.Before(from) {
		from = t
	}
	if t := now.Add(-farthest); from.Before(t) {
		from = t
	}

	added := 0
	var errs []error
	for _, cam := range cams {
		n, err := s.camera(ctx, cam, from, now, &d)
		added += n
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", cam.Name, err))
		}
	}
	if added > 0 && s.Saved != nil {
		s.Saved()
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	d.Checked = now
	for id, starts := range d.Clips { // forget those that won't be listed again
		var keep []int64
		for _, t := range starts {
			if t >= from.Add(-longest-time.Hour).UnixMilli() {
				keep = append(keep, t)
			}
		}
		d.Clips[id] = keep
	}
	return s.remember(ctx, d)
}

func (s *Sync) remember(ctx context.Context, d done) error {
	b, err := json.Marshal(d)
	if err != nil {
		return err
	}
	return s.Settings.SetSetting(ctx, doneKey, string(b))
}

// events lists a camera's clips from now back to from, or as far back as Google goes. Google refuses
// to list more than a day at once, and maybe what is older than the plan keeps: ask for a day at a
// time, and for less until it answers.
func (s *Sync) events(ctx context.Context, cam Camera, from, now time.Time) ([]Event, error) {
	if r, ok := s.reach[cam.ID]; ok && now.Before(r.until) && from.Before(now.Add(-r.back)) {
		from = now.Add(-r.back)
	}
	var out []Event
	seen := map[int64]bool{}
	for to, span := now, lookBack; to.After(from); {
		start := to.Add(-span)
		if start.Before(from) {
			start = from
		}
		evs, err := s.client.Events(ctx, cam.ID, start, to)
		var no *refusal
		if errors.As(err, &no) && no.code == http.StatusBadRequest {
			if span = to.Sub(start) / 2; span >= shortest {
				continue
			}
			if to.Equal(now) { // not even the last hour or two: something else is wrong
				delete(s.reach, cam.ID)
				return nil, err
			}
			back := now.Sub(to)
			s.reach[cam.ID] = reach{back, now.Add(24 * time.Hour)}
			s.Log.Info("Google lists no older clips of this camera", "camera", cam.Name, "back", back)
			break
		}
		if err != nil {
			return nil, err
		}
		for _, e := range evs {
			if at := e.Start.UnixMilli(); !seen[at] { // one on the edge of two periods is in both
				seen[at] = true
				out = append(out, e)
			}
		}
		to = start
	}
	return out, nil
}

func (s *Sync) camera(ctx context.Context, cam Camera, from, now time.Time, d *done) (added int, err error) {
	evs, err := s.events(ctx, cam, from, now)
	if err != nil {
		return 0, err
	}
	var errs []error
	have := map[int64]bool{}
	for _, t := range d.Clips[cam.ID] {
		have[t] = true
	}
	for _, e := range evs {
		at := e.Start.UnixMilli()
		if have[at] || e.End().After(now.Add(-settled)) {
			continue
		}
		have[at] = true
		if e.Length > longest {
			s.Log.Warn("Google's clip is long: only its start is fetched", "camera", cam.Name, "length", e.Length, "fetched", longest)
			e.Length = longest
		}
		key := fmt.Sprint(cam.ID, at)
		path, err := s.fetch(ctx, cam, e)
		if err != nil {
			if ctx.Err() != nil {
				return added, ctx.Err()
			}
			if s.failed[key]++; s.failed[key] < attempts {
				errs = append(errs, fmt.Errorf("clip of %s: %w", e.Start.Local().Format("2 Jan 15:04:05"), err))
				continue // the others may be fine
			}
			s.Log.Error("giving up on one of Google's clips", "camera", cam.Name, "at", e.Start.Local(), "err", err)
		} else {
			added++
			s.Log.Info("fetched a clip from Google", "camera", cam.Name, "path", path)
		}
		delete(s.failed, key)
		d.Clips[cam.ID] = append(d.Clips[cam.ID], at)
		if err := s.remember(ctx, *d); err != nil {
			return added, err
		}
	}
	return added, errors.Join(errs...)
}

func (s *Sync) fetch(ctx context.Context, cam Camera, e Event) (string, error) {
	dir := filepath.Join(s.Root, s.Folder(cam.Name))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	path := filepath.Join(dir, e.Start.Local().Format("20060102-150405")+"_google.mp4")
	if _, err := os.Lstat(path); err == nil {
		return path, nil // it was fetched just before a crash
	}
	part := path + ".tmp"
	f, err := os.OpenFile(part, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return "", err
	}
	defer os.Remove(part) // unless it was renamed
	if err := errors.Join(s.client.Download(ctx, cam.ID, e, f), f.Close()); err != nil {
		return "", err
	}
	return path, os.Rename(part, path)
}
