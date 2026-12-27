package web

import (
	"context"
	"net/http"
	"slices"
	"strconv"

	"clipvault/internal/ghome"
)

// Google fetches the clips Google recorded. ghome.Sync does this.
type Google interface {
	State(ctx context.Context) ghome.State
	Fetch()
	SetInterval(ctx context.Context, minutes int) error
}

func (s *Server) google(ctx context.Context) ghome.State {
	if s.Google == nil {
		return ghome.State{}
	}
	return s.Google.State(ctx)
}

// fetchNow looks for new clips at Google without waiting for the next round. Open pages, this one
// included, show how it goes through the broker.
func (s *Server) fetchNow(w http.ResponseWriter, r *http.Request) {
	if !s.google(r.Context()).On {
		http.Error(w, "fetching clips from Google is not set up", http.StatusNotFound)
		return
	}
	s.log.Info("fetching from Google asked for", "by", s.user(r.Context()).Name)
	s.Google.Fetch()
	w.WriteHeader(http.StatusNoContent)
}

// saveInterval changes how often Google is asked for new clips.
func (s *Server) saveInterval(w http.ResponseWriter, r *http.Request) {
	if !s.google(r.Context()).On {
		http.Error(w, "fetching clips from Google is not set up", http.StatusNotFound)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<10)
	n, err := strconv.Atoi(r.PostFormValue("every"))
	if err != nil || !slices.Contains(ghome.Intervals, n) {
		http.Error(w, "that isn't one of the choices", http.StatusBadRequest)
		return
	}
	if err := s.Google.SetInterval(r.Context(), n); err != nil {
		s.fail(w, err)
		return
	}
	s.log.Info("fetching from Google changed", "minutes", n, "by", s.user(r.Context()).Name)
	http.Redirect(w, r, "/schedule?done=google", http.StatusSeeOther)
}
