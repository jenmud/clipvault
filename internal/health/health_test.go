package health

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"clipvault/internal/alert"
)

type memory map[string]string

func (m memory) Setting(_ context.Context, k string) (string, error) { return m[k], nil }
func (m memory) SetSetting(_ context.Context, k, v string) error     { m[k] = v; return nil }

func TestAlerts(t *testing.T) {
	ctx, db := context.Background(), memory{}
	var sent []string
	var down bool
	var now []Problem
	start := func() *Monitor {
		m := &Monitor{Store: db, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
			Checks: []func(context.Context) []Problem{func(context.Context) []Problem { return now }},
			Send: func(_ context.Context, a alert.Message) error {
				if down {
					return errors.New("no network")
				}
				sent = append(sent, a.Title)
				return nil
			}}
		m.load(ctx)
		return m
	}
	m, t0 := start(), time.Now()
	at := func(after time.Duration, want ...string) {
		t.Helper()
		sent = nil
		m.step(ctx, t0.Add(after))
		if strings.Join(sent, "|") != strings.Join(want, "|") {
			t.Errorf("after %v: sent %q, want %q", after, sent, want)
		}
	}
	at(0)
	now = []Problem{{Key: "a", Title: "A", Grace: 10 * time.Minute}}
	at(time.Minute)
	now = nil
	at(2 * time.Minute) // over within the grace period: not a word
	now = []Problem{{Key: "a", Title: "A", Grace: 10 * time.Minute}}
	at(3 * time.Minute)
	if len(m.Problems()) != 0 {
		t.Error("shown too early")
	}
	down = true
	at(14 * time.Minute)
	if len(m.Problems()) != 1 {
		t.Error("not shown")
	}
	down = false
	at(15*time.Minute, "A") // sent as soon as it can be
	at(16 * time.Minute)
	m = start() // a restart doesn't repeat it
	at(17 * time.Minute)
	if len(m.Problems()) != 1 {
		t.Error("not shown after a restart")
	}
	at(25*time.Hour, "Still: A")
	at(26 * time.Hour)
	now = nil
	down = true
	at(27 * time.Hour)
	if len(m.Problems()) != 0 {
		t.Error("still shown once solved")
	}
	down = false
	at(28*time.Hour, "Fixed: A")
	at(29 * time.Hour)
	if db[setting] != "{}" {
		t.Errorf("left behind: %s", db[setting])
	}
}
