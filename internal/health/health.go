// Package health notices when ClipVault can't do its job and says so, once.
package health

import (
	"context"
	"encoding/json"
	"log/slog"
	"sort"
	"sync"
	"time"

	"clipvault/internal/alert"
)

// Problem is something the owner should know about.
type Problem struct {
	Key   string // stays the same while the problem lasts
	Title string
	Text  string
	Grace time.Duration // how long it may last before it counts
}

type Store interface {
	Setting(ctx context.Context, key string) (string, error)
	SetSetting(ctx context.Context, key, value string) error
}

type Monitor struct {
	Checks  []func(context.Context) []Problem
	Send    func(context.Context, alert.Message) error // nil: only show problems on the page
	Store   Store                                      // remembers what was sent, across restarts
	Changed func()
	Log     *slog.Logger

	mu    sync.Mutex
	known map[string]*state
}

type state struct {
	Title string    `json:"title"`
	Text  string    `json:"text"`
	Since time.Time `json:"since"`
	Sent  time.Time `json:"sent"` // zero: not yet
	shown bool
	grace time.Duration
}

const (
	every   = 30 * time.Second
	remind  = 24 * time.Hour
	setting = "problems"
)

// Run checks until ctx ends.
func (m *Monitor) Run(ctx context.Context) {
	m.load(ctx)
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		m.step(ctx, time.Now())
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (m *Monitor) load(ctx context.Context) {
	known := map[string]*state{}
	if s, err := m.Store.Setting(ctx, setting); err == nil && s != "" {
		_ = json.Unmarshal([]byte(s), &known)
	}
	for k, s := range known {
		if s == nil {
			delete(known, k)
		}
	}
	m.mu.Lock()
	m.known = known
	m.mu.Unlock()
}

func (m *Monitor) step(ctx context.Context, now time.Time) {
	found := map[string]Problem{}
	for _, c := range m.Checks {
		for _, p := range c(ctx) {
			found[p.Key] = p
		}
	}
	if ctx.Err() != nil {
		return // shutting down: a check cut short proves nothing
	}
	type job struct {
		key string
		msg alert.Message
	}
	var jobs []job
	changed, dirty := false, false
	m.mu.Lock()
	for k, p := range found {
		s := m.known[k]
		if s == nil {
			s = &state{Since: now}
			m.known[k] = s
			dirty = true
		}
		if s.Title != p.Title || s.Text != p.Text {
			s.Title, s.Text = p.Title, p.Text
			dirty, changed = true, changed || s.shown
		}
		s.grace = p.Grace
		if now.Sub(s.Since) < p.Grace {
			continue
		}
		if !s.shown {
			s.shown, changed = true, true
			m.Log.Warn("problem", "what", p.Title, "detail", p.Text)
		}
		if m.Send != nil && (s.Sent.IsZero() || now.Sub(s.Sent) >= remind) {
			title := p.Title
			if !s.Sent.IsZero() {
				title = "Still: " + title
			}
			jobs = append(jobs, job{k, alert.Message{Kind: alert.Problem, Title: title, Text: p.Text}})
		}
	}
	for k, s := range m.known {
		if _, still := found[k]; still {
			continue
		}
		changed = changed || s.shown
		if s.shown {
			m.Log.Info("problem solved", "what", s.Title)
			s.shown = false
		}
		if m.Send == nil || s.Sent.IsZero() { // nobody was told, so there is nothing to take back
			delete(m.known, k)
			dirty = true
			continue
		}
		jobs = append(jobs, job{k, alert.Message{Kind: alert.Fixed, Title: "Fixed: " + s.Title, Text: "This is working again."}})
	}
	m.mu.Unlock()

	sort.Slice(jobs, func(i, j int) bool { return jobs[i].key < jobs[j].key })
	for _, j := range jobs {
		if err := m.Send(ctx, j.msg); err != nil {
			m.Log.Warn("could not send alert, will try again", "err", err)
			continue
		}
		m.mu.Lock()
		if j.msg.Kind == alert.Fixed {
			delete(m.known, j.key)
		} else if s := m.known[j.key]; s != nil {
			s.Sent = now
		}
		m.mu.Unlock()
		dirty = true
	}
	if dirty {
		m.mu.Lock()
		b, _ := json.Marshal(m.known)
		m.mu.Unlock()
		if err := m.Store.SetSetting(ctx, setting, string(b)); err != nil && ctx.Err() == nil {
			m.Log.Warn("saving alert state", "err", err)
		}
	}
	if changed && m.Changed != nil {
		m.Changed()
	}
}

// Problems lists what is wrong now, for the page.
func (m *Monitor) Problems() []Problem {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []Problem
	for k, s := range m.known {
		if s.shown {
			out = append(out, Problem{Key: k, Title: s.Title, Text: s.Text})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}
