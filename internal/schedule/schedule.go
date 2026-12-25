// Package schedule decides when old clips are deleted. Admins change it on the Schedule page.
package schedule

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"clipvault/internal/purge"
)

const (
	planKey = "cleanup"
	lastKey = "cleanup_last"
)

// Settings is the part of the store this needs.
type Settings interface {
	Setting(ctx context.Context, key string) (string, error)
	SetSetting(ctx context.Context, key, value string) error
}

// Plan says when clips are deleted by themselves.
type Plan struct {
	On       bool      `json:"on"`     // delete clips by age
	Days     int       `json:"days"`   // that are older than this
	Weekdays [7]bool   `json:"week"`   // on these days, from Sunday
	Minute   int       `json:"minute"` // at this minute of the day
	MaxBytes int64     `json:"max"`    // whatever their age, delete the oldest above this size; 0 = no limit
	Saved    time.Time `json:"saved"`
}

// Run is the outcome of a clean-up.
type Run struct {
	At      time.Time `json:"at"`
	Deleted int       `json:"deleted"`
	Freed   int64     `json:"freed"`
	Failed  int       `json:"failed"`
}

// Default applies until someone saves the page. Deleting by age is off: that takes a decision.
func Default(age time.Duration, maxBytes int64) Plan {
	return Plan{Days: max(int(math.Ceil(age.Hours()/24)), 1), Weekdays: [7]bool{true, true, true, true, true, true, true}, Minute: 3 * 60, MaxBytes: maxBytes}
}

func Load(ctx context.Context, s Settings, def Plan) (Plan, error) {
	v, err := s.Setting(ctx, planKey)
	if err != nil || v == "" {
		return def, err
	}
	var p Plan
	if err := json.Unmarshal([]byte(v), &p); err != nil {
		return def, fmt.Errorf("reading the schedule: %w", err)
	}
	return p, nil
}

func (p Plan) Save(ctx context.Context, s Settings) error {
	p.Saved = time.Now()
	return put(ctx, s, planKey, p)
}

// Last is the latest clean-up, with a zero time if there was none.
func Last(ctx context.Context, s Settings) (r Run, err error) {
	v, err := s.Setting(ctx, lastKey)
	if err != nil || v == "" {
		return r, err
	}
	return r, json.Unmarshal([]byte(v), &r)
}

func put(ctx context.Context, s Settings, key string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return s.SetSetting(ctx, key, string(b))
}

// Check says what is wrong with a plan. No clip younger than floor may be deleted.
func (p Plan) Check(floor time.Duration) error {
	switch {
	case p.Days < 1 || p.Days > 3650:
		return errors.New("the age has to be between 1 and 3650 days")
	case p.Age() < floor:
		return fmt.Errorf("clips younger than %.0f hours are never deleted (CLIPVAULT_MIN_RETENTION)", floor.Hours())
	case p.Minute < 0 || p.Minute >= 24*60:
		return errors.New("the time isn't right")
	case p.On && p.Weekdays == [7]bool{}:
		return errors.New("pick at least one day")
	case p.MaxBytes < 0:
		return errors.New("the size limit isn't right")
	}
	return nil
}

func (p Plan) Age() time.Duration { return time.Duration(p.Days) * 24 * time.Hour }

// Next is the first clean-up after now, or a zero time if there will be none.
func (p Plan) Next(now time.Time) time.Time {
	for i := 0; i <= 7 && p.On; i++ {
		if t := p.on(now, i); p.Weekdays[t.Weekday()] && t.After(now) {
			return t
		}
	}
	return time.Time{}
}

// Due reports whether a clean-up was planned since the last one and since the plan was saved.
func (p Plan) Due(now, last time.Time) bool {
	if last.Before(p.Saved) {
		last = p.Saved
	}
	for i := 0; i >= -7 && p.On; i-- {
		if t := p.on(now, i); p.Weekdays[t.Weekday()] && !t.After(now) {
			return t.After(last)
		}
	}
	return false
}

// on is the time of the clean-up so many days from now.
func (p Plan) on(now time.Time, days int) time.Time {
	y, m, d := now.Date()
	return time.Date(y, m, d+days, 0, p.Minute, 0, 0, now.Location())
}

// Clean deletes what is too old and remembers how that went.
func (p Plan) Clean(ctx context.Context, s Settings, pu *purge.Purger) (Run, error) {
	at := time.Now()
	res, err := pu.Run(ctx, p.Age(), false)
	if err != nil {
		return Run{}, err
	}
	r := Run{At: at, Deleted: res.Deleted, Freed: res.FreedBytes, Failed: len(res.Errors)}
	return r, put(ctx, s, lastKey, r)
}
