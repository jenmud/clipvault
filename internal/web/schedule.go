package web

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"clipvault/internal/events"
	"clipvault/internal/purge"
	"clipvault/internal/schedule"
	"clipvault/internal/store"
	"clipvault/internal/web/views"
)

// removePicked deletes the clips that were selected on the page. Open pages, this one included,
// drop the cards through the broker.
func (s *Server) removePicked(w http.ResponseWriter, r *http.Request) {
	var in struct {
		IDs []int64 `json:"ids"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in); err != nil || len(in.IDs) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "no clips were selected"})
		return
	}
	// Closing the page must not stop it halfway.
	gone, err := s.purger.DeleteAll(context.WithoutCancel(r.Context()), in.IDs)
	out := map[string]any{"deleted": len(gone), "failed": len(in.IDs) - len(gone)}
	if err != nil {
		s.log.Warn("deleting clips", "deleted", len(gone), "err", err)
		out["error"] = strings.ReplaceAll(err.Error(), "\n", "; ")
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) plan(ctx context.Context) (schedule.Plan, error) {
	return schedule.Load(ctx, s.store, schedule.Default(s.cfg.Retention, s.cfg.MaxBytes))
}

func (s *Server) schedulePage(w http.ResponseWriter, r *http.Request) {
	p, err := s.plan(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}
	done := map[string]string{"saved": "Schedule saved.", "ran": "Clean-up finished.", "google": "Saved. ClipVault now checks Google this often."}[r.URL.Query().Get("done")]
	s.showSchedule(w, r, http.StatusOK, views.ScheduleVM{Plan: p, Done: done})
}

func (s *Server) showSchedule(w http.ResponseWriter, r *http.Request, code int, vm views.ScheduleVM) {
	ctx := r.Context()
	vm.User, vm.Now, vm.Google = s.user(ctx), time.Now(), s.google(ctx)
	var err1, err2 error
	vm.Totals, err1 = s.store.Totals(ctx)
	vm.Last, err2 = schedule.Last(ctx, s.store)
	if err := errors.Join(err1, err2); err != nil {
		s.fail(w, err)
		return
	}
	if vm.Plan.Check(s.cfg.MinRetention) == nil {
		var res purge.Result
		if res, err1 = s.purger.Run(ctx, vm.Plan.Age(), true); err1 != nil {
			vm.CantTell = err1.Error()
		}
		vm.Would, vm.WouldFree, vm.Kept = res.Deleted, res.FreedBytes, res.Kept
	}
	s.render(w, r, code, views.Schedule(vm))
}

func (s *Server) saveSchedule(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 8<<10)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "unreadable form", http.StatusBadRequest)
		return
	}
	p, err := readPlan(r)
	if err == nil {
		err = p.Check(s.cfg.MinRetention)
	}
	if err != nil {
		s.showSchedule(w, r, http.StatusBadRequest, views.ScheduleVM{Plan: p, Problem: "Not saved: " + err.Error() + "."})
		return
	}
	t, err := s.store.Totals(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}
	// A size limit works at once, so one that is already passed has to be confirmed.
	if limit := strconv.FormatInt(p.MaxBytes, 10); p.MaxBytes > 0 && t.Bytes > p.MaxBytes && r.PostForm.Get("sure") != limit {
		s.showSchedule(w, r, http.StatusConflict, views.ScheduleVM{Plan: p, Sure: limit})
		return
	}
	if err := p.Save(r.Context(), s.store); err != nil {
		s.fail(w, err)
		return
	}
	s.log.Info("schedule saved", "on", p.On, "days", p.Days, "max", p.MaxBytes, "by", s.user(r.Context()).Name)
	s.broker.Publish(events.Event{Kind: events.Refresh}) // also has the size limit looked at
	http.Redirect(w, r, "/schedule?done=saved", http.StatusSeeOther)
}

// readPlan reads the form. What can't be read is left at a value that Check refuses.
func readPlan(r *http.Request) (schedule.Plan, error) {
	f := r.PostForm
	p := schedule.Plan{On: f.Get("on") == "1"}
	p.Days, _ = strconv.Atoi(strings.TrimSpace(f.Get("days")))
	for _, d := range f["day"] {
		if n, err := strconv.Atoi(d); err == nil && n >= 0 && n < 7 {
			p.Weekdays[n] = true
		}
	}
	at, err := time.Parse("15:04", f.Get("time"))
	if err != nil {
		return p, errors.New("the time isn't right")
	}
	p.Minute = at.Hour()*60 + at.Minute()
	if v := strings.TrimSpace(f.Get("max")); f.Get("limit") == "1" {
		gb, err := strconv.ParseFloat(v, 64)
		if err != nil || !(gb >= 0.1) || gb > 1<<20 {
			return p, errors.New("the size limit has to be a number of GB")
		}
		p.MaxBytes = int64(math.Round(gb * (1 << 30)))
	}
	return p, nil
}

// cleanNow does what the schedule would do, with the age that was saved.
func (s *Server) cleanNow(w http.ResponseWriter, r *http.Request) {
	ctx := context.WithoutCancel(r.Context()) // closing the page must not stop it halfway
	p, err := s.plan(ctx)
	if err != nil {
		s.fail(w, err)
		return
	}
	s.log.Info("clean-up started by hand", "by", s.user(ctx).Name)
	if _, err := p.Clean(ctx, s.store, s.purger); err != nil {
		s.showSchedule(w, r, http.StatusConflict, views.ScheduleVM{Plan: p, Problem: "Nothing was deleted: " + err.Error() + "."})
		return
	}
	http.Redirect(w, r, "/schedule?done=ran", http.StatusSeeOther)
}

// layoutOf is how someone wants the clips laid out. The page remembers it in a cookie, so that it
// is right from the first moment.
func layoutOf(r *http.Request) string {
	if c, err := r.Cookie("layout"); err == nil {
		for _, l := range views.Layouts {
			if l.Key == c.Value {
				return l.Key
			}
		}
	}
	return "medium"
}

var _ schedule.Settings = (*store.Store)(nil)
