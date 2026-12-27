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
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	settled  = time.Minute         // an event that ended this recently may still grow
	lookBack = 24 * time.Hour      // at least this far, for clips that Google has late
	farthest = 30 * 24 * time.Hour // after being off for long
	longest  = 10 * time.Minute    // of one clip
	attempts = 5                   // at one clip
	shortest = time.Hour           // period to ask for

	accountKey = "google_account"
	doneKey    = "google_clips"
	everyKey   = "google_every" // minutes
)

// Intervals are the choices for how many minutes there are between looks. Google forgets clips after
// a few hours without a subscription, so there is nothing longer.
var Intervals = []int{1, 2, 5, 10, 15, 30, 60}

const usual = 2

// Interval is how many minutes there are between looks for new clips.
func Interval(ctx context.Context, s Settings) (int, error) {
	v, err := s.Setting(ctx, everyKey)
	if err != nil {
		return usual, err
	}
	if n, err := strconv.Atoi(v); err == nil && slices.Contains(Intervals, n) {
		return n, nil
	}
	return usual, nil
}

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
	Changed  func()       // when State has changed; may be nil
	Moved    func()       // when only State.Progress has; may be nil
	Log      *slog.Logger
	New      func(Account) *Client

	client *Client
	failed map[string]int
	reach  map[string]reach
	byHand bool // this round was asked for

	mu      sync.Mutex
	problem string
	asked   bool          // someone wants a round now
	wake    chan struct{} // ends the wait for the next one
	result  string        // of the last round that was asked for, until the next one
	bad     bool          // ... and it failed

	progress Progress
	told     time.Time // when Moved was last called in this round, if it was
}

// Progress is how far a round has got. First every camera is asked for its list, then the clips are
// downloaded.
type Progress struct {
	Camera    string // empty until Google has listed the cameras
	Step, Of  int    // cameras, or clips once downloading
	Download  bool
	Got, Size int64 // bytes of this clip; Size is 0 when Google doesn't say
}

// Share is the part of the downloads that is done, from 0 to 1, or -1 if that can't be told.
func (p Progress) Share() float64 {
	if !p.Download || p.Of < 1 || p.Of == 1 && p.Size <= 0 {
		return -1
	}
	part := 0.0
	if p.Size > 0 {
		part = min(float64(p.Got)/float64(p.Size), 1)
	}
	return (float64(p.Step-1) + part) / float64(p.Of)
}

// State is what the page shows about fetching.
type State struct {
	On     bool // there is a sign-in
	Busy   bool // a round was asked for and isn't over
	Every  int  // minutes between looks
	Result string
	Bad    bool

	Progress Progress // while Busy or downloading
}

var errAway = errors.New("the recordings folder can't be reached")

func (s *Sync) State(ctx context.Context) State {
	a, err := Load(ctx, s.Settings)
	every, _ := Interval(ctx, s.Settings)
	s.mu.Lock()
	defer s.mu.Unlock()
	return State{On: err == nil && a.Token != "", Every: every, Busy: s.asked, Result: s.result, Bad: s.bad, Progress: s.progress}
}

// Fetch has Run look for new clips now, or right after the round it is busy with.
func (s *Sync) Fetch() {
	s.mu.Lock()
	if s.asked {
		s.mu.Unlock()
		return
	}
	s.asked, s.result, s.bad = true, "", false
	select {
	case s.waker() <- struct{}{}:
	default:
	}
	s.mu.Unlock()
	s.changed()
}

// SetInterval changes how often Run looks, starting with a look now.
func (s *Sync) SetInterval(ctx context.Context, minutes int) error {
	if !slices.Contains(Intervals, minutes) {
		return errors.New("that isn't one of the choices")
	}
	if err := s.Settings.SetSetting(ctx, everyKey, strconv.Itoa(minutes)); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	select {
	case s.waker() <- struct{}{}:
	default:
	}
	return nil
}

// waker returns the channel that Run waits on. The caller holds s.mu.
func (s *Sync) waker() chan struct{} {
	if s.wake == nil {
		s.wake = make(chan struct{}, 1)
	}
	return s.wake
}

const moveEvery = 250 * time.Millisecond

// report notes how far the round is. The page hears of each step, and now and then of the bytes, but
// not of a round that nobody asked for until it finds something.
func (s *Sync) report(p Progress) {
	s.mu.Lock()
	step := p.Download != s.progress.Download || p.Step != s.progress.Step || p.Camera != s.progress.Camera
	s.progress = p
	tell := (p.Download || s.asked) && (step || time.Since(s.told) >= moveEvery)
	if tell {
		s.told = time.Now()
	}
	s.mu.Unlock()
	if tell && s.Moved != nil {
		s.Moved()
	}
}

func (s *Sync) changed() {
	if s.Changed != nil {
		s.Changed()
	}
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
	s.mu.Lock()
	wake := s.waker()
	s.mu.Unlock()
	for {
		s.mu.Lock()
		s.byHand = s.asked
		select {
		case <-wake: // this is the round it asks for
		default:
		}
		s.mu.Unlock()
		added, err := s.round(ctx)
		if ctx.Err() != nil {
			return
		}
		s.mu.Lock()
		news := s.byHand || s.result != "" || !s.told.IsZero()
		s.progress, s.told = Progress{}, time.Time{}
		if s.byHand {
			s.asked = false
			s.result, s.bad = said(added, err), err != nil
		} else {
			s.result, s.bad = "", false
		}
		if errors.Is(err, errAway) {
			err = nil // it is reported already
		}
		s.problem = ""
		if err != nil {
			s.problem = err.Error()
		}
		s.mu.Unlock()
		if news {
			s.changed()
		}
		every, _ := Interval(ctx, s.Settings) // read last: it may have been changed meanwhile
		wait := time.Duration(every) * time.Minute
		if err != nil {
			s.Log.Warn("Google's clips", "err", err)
			wait = max(wait, 10*time.Minute) // don't knock on Google's door all day
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		case <-wake:
		}
	}
}

// said puts the outcome of a round in words.
func said(added int, err error) string {
	found := fmt.Sprintf("Fetched %d new clips from Google.", added)
	switch {
	case added == 1:
		found = "Fetched 1 new clip from Google."
	case added == 0:
		found = "Google has no new clips. One shows up here about a minute after it ends."
	}
	if err == nil {
		return found
	}
	why, _, _ := strings.Cut(err.Error(), "\n") // one for each camera
	why = "Fetching from Google failed: " + strings.TrimSuffix(why, ".") + "."
	if added > 0 {
		return found + " " + why
	}
	return why
}

// Once fetches what is new.
func (s *Sync) Once(ctx context.Context) error {
	_, err := s.round(ctx)
	if errors.Is(err, errAway) {
		return nil // it is reported already
	}
	return err
}

func (s *Sync) round(ctx context.Context) (added int, err error) {
	a, err := Load(ctx, s.Settings)
	if err != nil || a.Token == "" {
		return 0, err
	}
	if s.Check != nil && s.Check() != nil {
		return 0, errAway
	}
	if s.client == nil || s.client.Account != a {
		s.client, s.failed, s.reach = s.New(a), map[string]int{}, map[string]reach{}
	}
	cams, err := s.client.Cameras(ctx)
	if err != nil {
		return 0, err
	}
	if len(cams) == 0 {
		return 0, errors.New("this Google account sees no Nest cameras: is it a member of your home in Google Home?")
	}

	d := done{}
	v, err := s.Settings.Setting(ctx, doneKey)
	if err != nil {
		return 0, err
	}
	if v != "" {
		if err := json.Unmarshal([]byte(v), &d); err != nil {
			return 0, err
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

	var errs []error
	var jobs []job
	for i, cam := range cams {
		s.report(Progress{Camera: cam.Name, Step: i + 1, Of: len(cams)})
		evs, err := s.wanted(ctx, cam, from, now, d)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", cam.Name, err))
		}
		for _, e := range evs {
			jobs = append(jobs, job{cam, e})
		}
	}
	for i, j := range jobs {
		if ctx.Err() != nil {
			break
		}
		p := Progress{Camera: j.cam.Name, Step: i + 1, Of: len(jobs), Download: true}
		s.report(p)
		ok, err := s.get(ctx, j, &d, func(n, size int64) {
			p.Got, p.Size = n, size
			s.report(p)
		})
		if ok {
			added++
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", j.cam.Name, err))
		}
	}
	if added > 0 && s.Saved != nil {
		s.Saved()
	}
	if ctx.Err() != nil {
		return added, ctx.Err()
	}
	if len(errs) > 0 {
		return added, errors.Join(errs...)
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
	return added, s.remember(ctx, d)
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

// job is a clip to download.
type job struct {
	cam Camera
	Event
}

// wanted lists the clips of a camera that are over and haven't been fetched.
func (s *Sync) wanted(ctx context.Context, cam Camera, from, now time.Time, d done) ([]Event, error) {
	evs, err := s.events(ctx, cam, from, now)
	if err != nil {
		return nil, err
	}
	have := map[int64]bool{}
	for _, t := range d.Clips[cam.ID] {
		have[t] = true
	}
	var out []Event
	for _, e := range evs {
		at := e.Start.UnixMilli()
		if have[at] || e.End().After(now.Add(-settled)) {
			continue
		}
		have[at] = true
		out = append(out, e)
	}
	return out, nil
}

// get downloads a clip and remembers that. It reports whether there is a new clip.
func (s *Sync) get(ctx context.Context, j job, d *done, got func(n, size int64)) (bool, error) {
	cam, e, at := j.cam, j.Event, j.Start.UnixMilli()
	if e.Length > longest {
		s.Log.Warn("Google's clip is long: only its start is fetched", "camera", cam.Name, "length", e.Length, "fetched", longest)
		e.Length = longest
	}
	key := fmt.Sprint(cam.ID, at)
	path, err := s.fetch(ctx, cam, e, got)
	if err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if !s.byHand { // pressing a button a few times must not give up on a clip
			s.failed[key]++
		}
		if s.failed[key] < attempts {
			return false, fmt.Errorf("clip of %s: %w", e.Start.Local().Format("2 Jan 15:04:05"), err)
		}
		s.Log.Error("giving up on one of Google's clips", "camera", cam.Name, "at", e.Start.Local(), "err", err)
	} else {
		s.Log.Info("fetched a clip from Google", "camera", cam.Name, "path", path)
	}
	delete(s.failed, key)
	d.Clips[cam.ID] = append(d.Clips[cam.ID], at)
	return err == nil, s.remember(ctx, *d)
}

func (s *Sync) fetch(ctx context.Context, cam Camera, e Event, got func(n, size int64)) (string, error) {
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
	if err := errors.Join(s.client.Download(ctx, cam.ID, e, f, got), f.Close()); err != nil {
		return "", err
	}
	return path, os.Rename(part, path)
}
