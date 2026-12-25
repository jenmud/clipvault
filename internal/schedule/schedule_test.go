package schedule

import (
	"testing"
	"time"
)

func TestTimes(t *testing.T) {
	at := func(day, hour int) time.Time { return time.Date(2026, 12, day, hour, 0, 0, 0, time.Local) } // the 20th is a Sunday
	p := Default(336*time.Hour, 5)
	if p.On || p.Days != 14 || p.MaxBytes != 5 || !p.Next(at(20, 1)).IsZero() || p.Due(at(20, 4), time.Time{}) {
		t.Fatalf("nothing may be deleted by age until someone says so: %+v", p)
	}
	p.On, p.Weekdays, p.Saved = true, [7]bool{time.Sunday: true, time.Wednesday: true}, at(20, 1) // at 3:00
	for _, x := range []struct{ now, want time.Time }{{at(20, 1), at(20, 3)}, {at(20, 3), at(23, 3)}, {at(23, 4), at(27, 3)}} {
		if got := p.Next(x.now); !got.Equal(x.want) {
			t.Errorf("next after %s: %s", x.now, got)
		}
	}
	for _, x := range []struct {
		now, last time.Time
		want      bool
	}{
		{at(20, 2), time.Time{}, false}, // saved after the previous one
		{at(20, 3), time.Time{}, true},
		{at(20, 4), at(20, 3), false},
		{at(22, 4), at(20, 3), false},
		{at(25, 9), at(20, 3), true}, // it was switched off on Wednesday
		{at(25, 9), at(24, 3), false},
	} {
		if got := p.Due(x.now, x.last); got != x.want {
			t.Errorf("due at %s after %s: %v", x.now, x.last, got)
		}
	}
	p.Saved = at(23, 12)
	if p.Due(at(23, 13), at(20, 3)) {
		t.Error("a new plan must not make up for the old one")
	}
	if p.Check(24*time.Hour) != nil || p.Check(15*24*time.Hour) == nil {
		t.Error("the minimum age")
	}
	p.Weekdays = [7]bool{}
	if p.Check(0) == nil {
		t.Error("no days")
	}
}
