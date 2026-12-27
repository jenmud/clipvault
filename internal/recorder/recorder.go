// Package recorder saves a clip whenever a Nest camera reports something.
package recorder

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"clipvault/internal/events"
	"clipvault/internal/media"
	"clipvault/internal/nest"
)

type Options struct {
	Root     string                // recordings folder
	Length   time.Duration         // keep recording this long after the last event
	Max      time.Duration         // longest single clip
	Triggers map[nest.Trigger]bool // events that start a clip
	Check    func() error          // whether the recordings folder is really there
	Saved    func(path string)     // told about every finished clip, if set

	Preroll        time.Duration // start clips this long before the event; 0 = off
	PrerollCameras []string      // names, or "all"; their streams stay open all the time
}

const (
	staleAfter = 2 * time.Minute  // events older than this (after an outage) are not worth a clip
	cooldown   = 30 * time.Second // after a failure, to stay inside Google's rate limits
	relist     = time.Hour        // pick up new or renamed cameras
)

// Setting is where the switch for recording is kept: "1" is on. Without it recording is off, and the
// clips come from Google.
const Setting = "recording"

type State string

const (
	Off        State = "off"
	Connecting State = "connecting"
	Listening  State = "listening"
	Recording  State = "recording"
	Failed     State = "failed"
)

// Status is what the page header shows.
type Status struct {
	State   State
	On      bool // events start a clip
	Cameras int
	Active  []string // cameras recording now
	Problem string

	Offline string               // why Google can't be reached, if it can't
	SignIn  bool                 // ... because the sign-in has ended
	Failing map[string]string    // cameras whose last two clips or more failed, and why
	Gone    []string             // cameras Google stopped listing
	Heard   map[string]time.Time // when each camera, by folder, last reported anything since the start
}

type Recorder struct {
	opt    Options
	nest   *nest.Client
	media  *media.Tools
	broker *events.Broker
	log    *slog.Logger
	wg     sync.WaitGroup

	mu      sync.Mutex
	on      bool            // events start a clip; without it cameras can only be watched
	ctx     context.Context // while Run runs
	cams    map[string]camera
	active  map[string]*session
	retryAt map[string]time.Time
	online  bool
	problem string            // connection trouble
	failed  map[string]string // per-camera trouble, cleared by the next good clip
	fails   map[string]int    // failures in a row
	signIn  bool
	heard   map[string]time.Time
	gone    map[string]string
	warm    map[string]*warm     // cameras whose stream stays open
	ended   map[string]time.Time // the last picture of each camera's last clip
}

type camera struct {
	nest.Camera
	dir string
}

type session struct {
	name    string
	start   time.Time
	until   time.Time
	trigger nest.Trigger
	wake    chan struct{}
	closing bool        // recording is over and the clip is being saved
	next    *nest.Event // came in meanwhile, and gets a clip of its own
}

func New(opt Options, n *nest.Client, m *media.Tools, b *events.Broker, log *slog.Logger) *Recorder {
	return &Recorder{opt: opt, nest: n, media: m, broker: b, log: log,
		cams: map[string]camera{}, active: map[string]*session{}, retryAt: map[string]time.Time{}, failed: map[string]string{},
		fails: map[string]int{}, heard: map[string]time.Time{}, gone: map[string]string{},
		warm: map[string]*warm{}, ended: map[string]time.Time{}}
}

// Run listens for events until ctx ends, then waits for clips in progress to be saved.
func (r *Recorder) Run(ctx context.Context) {
	r.mu.Lock()
	r.ctx = ctx
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		r.ctx = nil // nothing new starts while waiting
		r.mu.Unlock()
		r.wg.Wait()
	}()
	if r.opt.Check == nil || r.opt.Check() == nil {
		r.salvage()
	}
	backoff := time.Second
	var listed time.Time
	healthy := true
	for ctx.Err() == nil {
		err := func() error {
			if time.Since(listed) > relist {
				if err := r.refreshCameras(ctx); err != nil {
					return err
				}
				listed = time.Now()
				r.keepWarm()
			}
			if healthy {
				r.setOnline() // the pull below can sit quietly for a minute
			}
			evs, err := r.nest.Pull(ctx)
			if err != nil {
				return err
			}
			r.setOnline()
			for _, e := range evs {
				r.handle(ctx, e)
			}
			return nil
		}()
		if ctx.Err() != nil {
			return
		}
		healthy = err == nil
		if healthy {
			backoff = time.Second
			continue
		}
		r.log.Warn("nest", "err", err, "retry_in", backoff)
		r.setProblem(err)
		select {
		case <-ctx.Done():
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, time.Minute)
	}
}

func (r *Recorder) refreshCameras(ctx context.Context) error {
	list, err := r.nest.Cameras(ctx)
	if err != nil {
		return err
	}
	if len(list) == 0 {
		return errors.New("no cameras shared with ClipVault: run `clipvault connect` and tick them")
	}
	dirs := map[string]bool{}
	cams := map[string]camera{}
	for _, c := range list {
		dir := Folder(c.Name)
		for n := 2; dirs[dir]; n++ {
			dir = fmt.Sprintf("%s_%d", Folder(c.Name), n)
		}
		dirs[dir] = true
		cams[c.ID] = camera{Camera: c, dir: dir}
	}
	r.mu.Lock()
	for id, c := range r.cams {
		if _, ok := cams[id]; !ok {
			r.gone[id] = c.Name
			delete(r.failed, id)
			delete(r.fails, id)
		}
	}
	for id := range cams {
		delete(r.gone, id)
	}
	changed := !maps.Equal(r.cams, cams)
	r.cams = cams
	r.mu.Unlock()
	if changed {
		r.broker.Publish(events.Event{Kind: events.Refresh}) // the page lists them
	}
	r.log.Info("nest cameras", "count", len(cams))
	return nil
}

var notWord = regexp.MustCompile(`[^\p{L}\p{N}]+`)

// Folder turns "Front Door" into "front_door".
func Folder(name string) string {
	s := strings.Trim(notWord.ReplaceAllString(strings.ToLower(name), "_"), "_")
	if strings.Trim(s, "0123456789_") == "" { // the scanner reads all-digit folders as dates
		s = strings.TrimSuffix("camera_"+s, "_")
	}
	return s
}

// handle starts a clip, or keeps the camera's current one going.
func (r *Recorder) handle(ctx context.Context, e nest.Event) {
	r.mu.Lock()
	r.heard[e.Device] = time.Now()
	r.mu.Unlock()
	ignore := func(why string) { r.log.Info("event ignored", "device", e.Device, "trigger", e.Trigger, "why", why) }
	if !r.opt.Triggers[e.Trigger] {
		ignore("not in CLIPVAULT_NEST_EVENTS")
		return
	}
	if late := time.Since(e.At); late > staleAfter {
		ignore("it is from " + late.Round(time.Second).String() + " ago")
		return
	}
	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.on {
		ignore("recording is switched off")
		return
	}
	cam, ok := r.cams[e.Device]
	if !ok {
		ignore("not one of the listed cameras")
		return
	}
	if s := r.active[e.Device]; s != nil && s.closing {
		if s.next == nil {
			s.next = &e
		} else if e.Trigger.Rank() > s.next.Trigger.Rank() {
			s.next.Trigger = e.Trigger
		}
		return
	} else if s != nil {
		s.until = now.Add(r.opt.Length)
		if e.Trigger.Rank() > s.trigger.Rank() {
			s.trigger = e.Trigger
		}
		select {
		case s.wake <- struct{}{}:
		default:
		}
		return
	}
	if now.Before(r.retryAt[e.Device]) {
		ignore("the last recording just failed")
		return
	}
	r.begin(ctx, cam, e)
}

// SetRecording switches recording on events on or off. A clip in progress is finished either way.
func (r *Recorder) SetRecording(on bool) {
	r.mu.Lock()
	r.on = on
	if !on { // nothing would clear these
		clear(r.failed)
		clear(r.fails)
		clear(r.retryAt)
	}
	r.mu.Unlock()
	r.keepWarm()
	r.changed()
}

// begin records a clip in the background. The caller holds r.mu.
func (r *Recorder) begin(ctx context.Context, cam camera, e nest.Event) {
	now := time.Now()
	s := &session{name: cam.Name, start: now, until: now.Add(r.opt.Length), trigger: e.Trigger, wake: make(chan struct{}, 1)}
	r.active[e.Device] = s
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		path, span, err := r.record(ctx, cam, s, e.At)
		r.mu.Lock()
		delete(r.active, e.Device)
		if err != nil && ctx.Err() == nil {
			if r.on {
				r.retryAt[e.Device] = time.Now().Add(cooldown)
				r.fails[e.Device]++
				r.failed[e.Device] = cam.Name + ": " + err.Error()
			}
			r.log.Error("clip failed", "camera", cam.Name, "err", err)
		} else if err == nil {
			delete(r.failed, e.Device)
			delete(r.fails, e.Device)
			r.log.Info("clip saved", "camera", cam.Name, "path", path, "clip_starts_after_event", span.start.Sub(e.At).Round(100*time.Millisecond))
			if s.next != nil && ctx.Err() == nil && r.on {
				r.begin(ctx, cam, *s.next)
			}
		}
		off := !r.on
		r.mu.Unlock()
		if off {
			r.keepWarm() // the stream was only still open for this clip
		}
		r.changed()
	}()
	r.log.Info("recording", "camera", cam.Name, "trigger", e.Trigger, "event_arrived_after", now.Sub(e.At).Round(100*time.Millisecond))
	go r.changed()
}

// record saves one clip and returns its path.
func (r *Recorder) record(ctx context.Context, cam camera, s *session, at time.Time) (string, span, error) {
	var took span
	if r.opt.Check != nil {
		if err := r.opt.Check(); err != nil {
			return "", took, err // or the clip would land on whatever disk is underneath
		}
	}
	dir := filepath.Join(r.opt.Root, cam.dir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", took, err
	}
	r.mu.Lock()
	w, want := r.warm[cam.ID], at.Add(-r.opt.Preroll)
	if end := r.ended[cam.ID]; end.After(want) {
		want = end // the clip before this one has the rest
	}
	r.mu.Unlock()
	var from *tap
	if w != nil {
		from = w.tap(want)
	}
	// The clock for the clip starts once the stream is up.
	var stream *nest.Stream
	opened := time.Now()
	if from != nil {
		stream, at, opened = from.Stream, from.from, from.from
	} else {
		cold, err := r.open(ctx, cam.Camera)
		if err != nil {
			return "", took, err
		}
		defer cold.Close()
		stream, opened = cold, time.Now()
	}
	r.mu.Lock()
	s.until = time.Now().Add(r.opt.Length)
	r.mu.Unlock()
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		for {
			r.mu.Lock()
			end := s.until
			if limit := opened.Add(r.opt.Max); end.After(limit) {
				end = limit
			}
			over := !time.Now().Before(end)
			s.closing = s.closing || over // together with the check, so that no event falls in between
			r.mu.Unlock()
			if over {
				cancel()
				return
			}
			select {
			case <-cctx.Done():
				return
			case <-s.wake:
			case <-time.After(time.Until(end)):
			}
		}
	}()

	name := func(later time.Duration) string {
		return filepath.Join(dir, at.Add(later).Local().Format("20060102-150405")+".mp4.part")
	}
	parts, took, err := capture(cctx, stream, from != nil && from.settled, name)
	if len(parts) == 0 {
		os.Remove(name(0))
	}
	for from != nil {
		from.Close()
		// A stream that was kept open can reach its end in the middle of a clip. Go on with the
		// one that replaced it.
		used := from.feed
		if cctx.Err() != nil || err != nil || len(parts) == 0 {
			break
		}
		if from = w.tap(took.end); from == nil {
			break
		} else if from.feed == used {
			from.Close()
			break
		}
		at = from.from
		for slices.Contains(parts, name(0)) {
			at = at.Add(time.Second)
		}
		var more []string
		var part span
		more, part, err = capture(cctx, from.Stream, from.settled, name)
		if len(more) == 0 {
			os.Remove(name(0))
			err = nil // what came before is good
			from.Close()
			break
		}
		parts, took.end = append(parts, more...), part.end
	}
	r.mu.Lock()
	s.closing = true
	if len(parts) > 0 {
		r.ended[cam.ID] = took.end
	}
	trigger := s.trigger
	r.mu.Unlock()
	if len(parts) == 0 {
		return "", took, err
	}
	var path string
	for i, part := range parts {
		out, ferr := r.finish(part, trigger)
		if err = errors.Join(err, ferr); ferr != nil {
			continue
		}
		if i < len(parts)-1 {
			r.log.Info("the picture size or the stream changed, so this goes on in another clip", "camera", cam.Name, "path", out)
		}
		path = out
	}
	return path, took, err
}

func (r *Recorder) open(ctx context.Context, cam nest.Camera) (*nest.Stream, error) {
	var s *nest.Stream
	err := twice(ctx, func() (err error) {
		s, err = r.nest.Open(ctx, cam)
		return err
	})
	return s, err
}

// twice tries again after a failure: battery cameras can need a moment to wake up.
func twice(ctx context.Context, try func() error) error {
	err := try()
	var ae *nest.APIError
	if err == nil || ctx.Err() != nil || (errors.As(err, &ae) && ae.Code == 429) {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(2 * time.Second):
	}
	return try()
}

// finish turns 20261222-101500.mp4.part into 20261222-101500_person.mp4.
func (r *Recorder) finish(part string, t nest.Trigger) (string, error) {
	out, err := r.rename(part, t)
	if err == nil && r.opt.Saved != nil {
		r.opt.Saved(out)
	}
	return out, err
}

func (r *Recorder) rename(part string, t nest.Trigger) (string, error) {
	base := strings.TrimSuffix(part, ".mp4.part") + "_" + string(t)
	out := base + ".mp4"
	for n := 2; ; n++ {
		if _, err := os.Lstat(out); errors.Is(err, fs.ErrNotExist) {
			break
		}
		out = fmt.Sprintf("%s-%d_%s.mp4", strings.TrimSuffix(part, ".mp4.part"), n, t)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	tmp := part + ".tmp"
	if err := r.media.Remux(ctx, part, tmp); err != nil {
		os.Remove(tmp)
		if !errors.Is(err, media.ErrNoFFmpeg) {
			r.log.Warn("could not tidy the clip, keeping it as recorded", "path", part, "err", err)
		}
		return out, os.Rename(part, out) // still a playable MP4
	}
	if err := os.Rename(tmp, out); err != nil {
		return "", err
	}
	return out, os.Remove(part)
}

var partRe = regexp.MustCompile(`^\d{8}-\d{6}\.mp4\.part$`)

// salvage saves clips that were cut off by a crash or power cut.
func (r *Recorder) salvage() {
	parts, _ := filepath.Glob(filepath.Join(r.opt.Root, "*", "*.mp4.part"))
	for _, p := range parts {
		st, err := os.Stat(p)
		if err != nil || !partRe.MatchString(filepath.Base(p)) || time.Since(st.ModTime()) < 30*time.Second {
			continue
		}
		if st.Size() == 0 {
			os.Remove(p)
		} else if out, err := r.finish(p, nest.Motion); err == nil {
			r.log.Info("recovered an interrupted clip", "path", out)
		}
	}
}

// Once records a single clip by camera name, for `clipvault record`.
func (r *Recorder) Once(ctx context.Context, name string, length time.Duration) (string, error) {
	if err := r.refreshCameras(ctx); err != nil {
		return "", err
	}
	var names []string
	for _, c := range r.cams {
		if strings.EqualFold(c.Name, name) || c.dir == Folder(name) {
			r.opt.Length = length
			now := time.Now()
			path, _, err := r.record(ctx, c, &session{trigger: nest.Manual, wake: make(chan struct{}, 1)}, now)
			return path, err
		}
		names = append(names, c.Name)
	}
	sort.Strings(names)
	return "", fmt.Errorf("no camera called %q; there is: %s", name, strings.Join(names, ", "))
}

// ---------- status ----------

func (r *Recorder) Status() Status {
	if r == nil {
		return Status{State: Off}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	st := Status{State: Connecting, On: r.on, Cameras: len(r.cams), Offline: r.problem, SignIn: r.signIn,
		Failing: map[string]string{}, Heard: map[string]time.Time{}}
	for id, c := range r.cams {
		if r.fails[id] >= 2 {
			st.Failing[c.Name] = r.failed[id]
		}
		st.Heard[c.dir] = r.heard[id]
	}
	for _, name := range r.gone {
		st.Gone = append(st.Gone, name)
	}
	sort.Strings(st.Gone)
	for _, s := range r.active {
		st.Active = append(st.Active, s.name)
	}
	sort.Strings(st.Active)
	switch {
	case len(st.Active) > 0:
		st.State = Recording
	case r.problem != "":
		st.State, st.Problem = Failed, r.problem
	case len(r.failed) > 0:
		var all []string
		for _, f := range r.failed {
			all = append(all, f)
		}
		sort.Strings(all)
		st.State, st.Problem = Failed, strings.Join(all, "; ")
	case r.online:
		st.State = Listening
	}
	return st
}

func (r *Recorder) changed() { r.broker.Publish(events.Event{Kind: events.Status}) }

func (r *Recorder) setOnline() {
	r.mu.Lock()
	was := r.online && r.problem == ""
	r.online, r.problem, r.signIn = true, "", false
	r.mu.Unlock()
	if !was {
		r.log.Info("waiting for camera events")
		r.changed()
	}
}

func (r *Recorder) setProblem(err error) {
	r.mu.Lock()
	same := r.problem == err.Error()
	r.problem, r.signIn = err.Error(), errors.Is(err, nest.ErrSignIn)
	r.mu.Unlock()
	if !same {
		r.changed()
	}
}
