package recorder

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/pion/rtp"

	"clipvault/internal/nest"
)

// Google reports an event a few seconds late, and opening a stream takes a few more. For cameras
// with a pre-roll a stream therefore stays open all the time, with its last seconds in memory,
// and a clip starts from those.

// Lowered in tests.
var (
	streamLife = 4*time.Minute + 50*time.Second // Google ends a session after five minutes unless it is extended
	lateEvent  = 20 * time.Second               // how late an event may arrive and still get its whole pre-roll
	keyEvery   = 4 * time.Second                // ask for a full picture this often: a clip can only start with one
	renewSpare = 20 * time.Second               // for asking Google and connecting
	retryFirst = 30 * time.Second               // after a failure; doubles up to retryMost
)

const (
	retryMost = 10 * time.Minute
	feedStall = 10 * time.Second // a stream without video for this long is dead
)

// feed is one open stream and what it sent last.
type feed struct {
	s      *nest.Stream
	opened time.Time
	keep   time.Duration
	quit   chan struct{}
	done   chan struct{} // closed when pump has returned

	mu      sync.Mutex
	buf     []nest.Packet
	keys    []int // where in buf a full picture starts
	keyTime uint32
	lastKey time.Time
	video   time.Time // when the last picture data arrived
	expires time.Time
	taps    []*nest.Stream
	dead    error
}

func newFeed(s *nest.Stream, keep time.Duration) *feed {
	now := time.Now()
	f := &feed{s: s, opened: now, keep: keep, quit: make(chan struct{}), done: make(chan struct{}), expires: now.Add(streamLife)}
	go f.pump()
	return f
}

func (f *feed) pump() {
	defer close(f.done)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-f.quit:
			f.end(errors.New("the stream was closed"))
			return
		case p := <-f.s.Packets:
			f.add(p)
		case <-f.s.Done():
			err := f.s.Err()
			if err == nil {
				err = errors.New("the camera ended the stream")
			}
			f.end(err)
			return
		case now := <-tick.C:
			f.mu.Lock()
			over, ask := now.After(f.expires), now.Sub(f.lastKey) > keyEvery
			stalled := now.Sub(f.video) > feedStall && now.Sub(f.opened) > firstPicture
			f.mu.Unlock()
			switch {
			case over:
				f.end(errors.New("the session is over"))
				return
			case stalled:
				f.end(errors.New("the camera stopped sending video"))
				return
			case ask:
				f.s.RequestKeyframe()
			}
		}
	}
}

func (f *feed) add(p nest.Packet) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !p.Sound {
		f.video = p.At
		// The parameter sets and the picture share a timestamp: only the first of them counts.
		if startsKey(p.RTP) && (len(f.keys) == 0 || p.RTP.Timestamp != f.keyTime) {
			f.keys, f.keyTime, f.lastKey = append(f.keys, len(f.buf)), p.RTP.Timestamp, p.At
		}
	}
	f.buf = append(f.buf, p)
	for _, t := range f.taps {
		t.Feed(p)
	}
	f.trim(p.At.Add(-f.keep))
}

// trim forgets what is older than cut, but keeps the full picture that the rest builds on.
func (f *feed) trim(cut time.Time) {
	drop := 0
	if len(f.keys) == 0 { // useless without a full picture
		drop = len(f.buf)
	} else {
		drop = f.keys[0]
		for len(f.keys) > 1 && !f.buf[f.keys[1]].At.After(cut) {
			f.keys = f.keys[1:]
			drop = f.keys[0]
		}
	}
	if drop == 0 {
		return
	}
	clear(f.buf[:drop]) // let go of the packets
	f.buf = f.buf[drop:]
	for i := range f.keys {
		f.keys[i] -= drop
	}
}

// startsKey reports whether a packet begins a full picture or the parameter sets before one.
func startsKey(p *rtp.Packet) bool {
	b := p.Payload
	if len(b) < 2 {
		return false
	}
	switch t := b[0] & 0x1f; t {
	case 5, 7: // picture, parameters
		return true
	case 24: // several in one packet, each after its length
		return len(b) > 3 && (b[3]&0x1f == 5 || b[3]&0x1f == 7)
	case 28: // the first piece of a large one
		return b[1]&0x80 != 0 && b[1]&0x1f == 5
	}
	return false
}

func (f *feed) end(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dead = err
	for _, t := range f.taps {
		t.End(err)
	}
	f.taps, f.buf, f.keys = nil, nil, nil
}

func (f *feed) state() (dead error, expires time.Time, busy bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.dead, f.expires, len(f.taps) > 0
}

// tap is a recording's view of a feed.
type tap struct {
	*nest.Stream
	feed    *feed
	from    time.Time // when its first picture arrived
	settled bool      // the stream is past its small start-up picture
}

func (t *tap) Close() {
	t.End(nil) // first, or a feed that waits for this reader would hold the lock
	f := t.feed
	f.mu.Lock()
	defer f.mu.Unlock()
	f.taps = slices.DeleteFunc(f.taps, func(s *nest.Stream) bool { return s == t.Stream })
}

// tap starts reading at the last full picture before want, or at the oldest one there is.
func (f *feed) tap(want time.Time) *tap {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.dead != nil {
		return nil
	}
	t := &tap{feed: f, from: time.Now()}
	var old []nest.Packet
	if len(f.keys) > 0 {
		at := f.keys[0]
		for _, k := range f.keys {
			if !f.buf[k].At.After(want) {
				at = k
			}
		}
		old, t.from = f.buf[at:], f.buf[at].At
	}
	t.settled = t.from.Sub(f.opened) >= shortStart
	t.Stream = f.s.Relay(old)
	f.taps = append(f.taps, t.Stream)
	return t
}

// warm keeps a camera's stream open.
type warm struct {
	name string
	keep time.Duration
	open func(context.Context) (*nest.Stream, error)
	log  *slog.Logger
	stop context.CancelFunc

	mu  sync.Mutex
	cur *feed // the one to record from
}

func (w *warm) tap(want time.Time) *tap {
	w.mu.Lock()
	f := w.cur
	w.mu.Unlock()
	if f == nil {
		return nil
	}
	return f.tap(want)
}

func (w *warm) set(f *feed) {
	w.mu.Lock()
	w.cur = f
	w.mu.Unlock()
}

// run opens the stream and replaces it in time, until ctx ends. Only run closes and extends streams.
func (w *warm) run(ctx context.Context) {
	var (
		cur, next *feed
		old       []*feed // replaced, but still being recorded from
		refused   bool    // Google does not extend cur
		told      bool    // ... and the log says so
		wait      = retryFirst
		retryAt   time.Time
		overlap   = w.keep + shortStart // a new stream needs this long to have as much in memory
	)
	shut := func(f *feed) {
		if f != nil {
			close(f.quit)
			f.s.Close()
			<-f.done
		}
	}
	defer func() {
		w.set(nil)
		for _, f := range append(old, cur, next) {
			shut(f)
		}
	}()
	failed := func(err error) {
		retryAt = time.Now().Add(wait)
		w.log.Warn("can't keep the camera's stream open; without it clips start late", "camera", w.name, "err", err, "retry_in", wait)
		wait = min(wait*2, retryMost)
	}
	tick := time.NewTicker(min(time.Second, streamLife/20))
	defer tick.Stop()
	for ; ctx.Err() == nil; wait1(ctx, tick) {
		old = slices.DeleteFunc(old, func(f *feed) bool {
			dead, _, busy := f.state()
			if dead == nil && busy {
				return false
			}
			shut(f)
			return true
		})
		if next != nil {
			if dead, _, _ := next.state(); dead != nil {
				shut(next)
				next = nil
				failed(dead)
			}
		}
		var left time.Duration
		if cur != nil {
			dead, expires, _ := cur.state()
			left = time.Until(expires)
			if dead != nil || (next != nil && time.Since(next.opened) >= overlap) {
				lived := time.Since(cur.opened)
				w.set(next)
				if dead != nil {
					shut(cur)
				} else {
					old = append(old, cur)
				}
				cur, next = next, nil
				refused = false
				if cur != nil {
					_, expires, _ = cur.state()
					left = time.Until(expires)
				} else if lived < streamLife/2 {
					failed(dead)
				}
			}
			if cur != nil && lifeOver(cur) {
				wait = retryFirst // it works
			}
		}
		if cur != nil && !refused && left < overlap+2*renewSpare {
			if err := extend(ctx, cur); err == nil {
				continue
			} else if ctx.Err() == nil {
				refused = true
				if !told {
					told = true
					w.log.Info("Google does not extend this camera's stream, so a new one replaces it each time; is it on battery?", "camera", w.name, "err", err)
				}
			}
		}
		if next != nil || time.Now().Before(retryAt) || (cur != nil && !(refused && left < overlap+renewSpare)) {
			continue
		}
		s, err := w.open(ctx)
		if err != nil {
			if ctx.Err() == nil {
				failed(err)
			}
			continue
		}
		f := newFeed(s, w.keep)
		if cur == nil {
			cur, refused = f, false
			w.set(f)
			w.log.Info("keeping the camera's stream open", "camera", w.name)
		} else {
			next = f
		}
	}
}

func wait1(ctx context.Context, t *time.Ticker) {
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

func lifeOver(f *feed) bool { return time.Since(f.opened) > streamLife/2 }

func extend(ctx context.Context, f *feed) error {
	ctx, cancel := context.WithTimeout(ctx, renewSpare)
	defer cancel()
	if err := f.s.Extend(ctx); err != nil {
		return err
	}
	f.mu.Lock()
	f.expires = time.Now().Add(streamLife)
	f.mu.Unlock()
	return nil
}

// wantsPreroll reports whether the settings name this camera.
func (o Options) wantsPreroll(c camera) bool {
	return o.Preroll > 0 && slices.ContainsFunc(o.PrerollCameras, func(n string) bool {
		return strings.EqualFold(n, "all") || strings.EqualFold(n, c.Name) || Folder(n) == c.dir
	})
}

// keepWarm starts and stops streams to match the cameras Google lists and the switch for recording.
func (r *Recorder) keepWarm() {
	if r.opt.Preroll <= 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	ctx := r.ctx
	if ctx == nil || len(r.cams) == 0 { // not started, stopping, or yet to hear which cameras there are
		return
	}
	for id, w := range r.warm {
		c, ok := r.cams[id]
		if !ok || !r.opt.wantsPreroll(c) || (!r.on && r.active[id] == nil) {
			w.stop()
			delete(r.warm, id)
		}
	}
	if !r.on {
		return
	}
	found := map[string]bool{"all": true}
	for id, c := range r.cams {
		found[Folder(c.Name)], found[c.dir] = true, true
		if r.warm[id] != nil || !r.opt.wantsPreroll(c) {
			continue
		}
		wctx, stop := context.WithCancel(ctx)
		w := &warm{name: c.Name, keep: r.opt.Preroll + lateEvent, log: r.log, stop: stop,
			open: func(ctx context.Context) (*nest.Stream, error) { return r.open(ctx, c.Camera) }}
		r.warm[id] = w
		r.wg.Add(1)
		go func() { defer r.wg.Done(); w.run(wctx) }()
	}
	for _, n := range r.opt.PrerollCameras {
		if !found[Folder(n)] {
			r.log.Warn("CLIPVAULT_PREROLL_CAMERAS names a camera that Google doesn't list", "name", n)
		}
	}
}
