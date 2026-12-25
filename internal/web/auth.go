package web

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/a-h/templ"
	"github.com/starfederation/datastar-go/datastar"

	"clipvault/internal/auth"
	"clipvault/internal/web/views"
)

// open lists what may be fetched without signing in. The purge webhook checks its own token.
func open(path string) bool {
	return path == "/login" || path == "/healthz" || path == "/api/webhooks/purge" || strings.HasPrefix(path, "/assets/")
}

// guard lets only signed-in visitors through.
func (s *Server) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Frame-Options", "DENY")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Content-Security-Policy", "frame-ancestors 'none'; base-uri 'none'; form-action 'self'; object-src 'none'")
		// The tunnel's address has HTTPS, so nothing, least of all a password, should go without it.
		// Only with a tunnel: at home the page may well be on plain HTTP.
		if s.cfg.Tunnel != "" {
			switch r.Header.Get("X-Forwarded-Proto") {
			case "https":
				h.Set("Strict-Transport-Security", "max-age=31536000")
			case "http":
				if r.Method != http.MethodGet && r.Method != http.MethodHead {
					http.Error(w, "use https", http.StatusForbidden)
					return
				}
				http.Redirect(w, r, "https://"+r.Host+r.URL.RequestURI(), http.StatusPermanentRedirect)
				return
			}
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.URL.Path != "/api/webhooks/purge" && !auth.SameOrigin(r) {
			http.Error(w, "this request came from another site", http.StatusForbidden)
			return
		}
		if !s.cfg.Auth || open(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		u, ok, err := s.auth.Who(r)
		if err != nil {
			s.fail(w, err)
			return
		}
		if ok {
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), userKey{}, u)))
			return
		}
		switch {
		case r.Header.Get("Datastar-Request") != "":
			_ = datastar.NewSSE(w, r).Redirect("/login")
		case r.Method == http.MethodGet && strings.Contains(r.Header.Get("Accept"), "text/html"):
			http.Redirect(w, r, "/login?next="+url.QueryEscape(r.URL.RequestURI()), http.StatusSeeOther)
		default:
			http.Error(w, "sign in first", http.StatusUnauthorized)
		}
	})
}

func (s *Server) loginPage(w http.ResponseWriter, r *http.Request) {
	next := auth.Next(r.URL.Query().Get("next"))
	if _, ok, err := s.auth.Who(r); ok && err == nil || !s.cfg.Auth {
		http.Redirect(w, r, next, http.StatusSeeOther)
		return
	}
	set, err := s.auth.Ready(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}
	s.render(w, r, http.StatusOK, views.Login(set, next, "", ""))
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 8<<10)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "unreadable form", http.StatusBadRequest)
		return
	}
	next := auth.Next(r.PostForm.Get("next"))
	name := r.PostForm.Get("name")
	token, err := s.auth.Login(r.Context(), s.auth.From(r), name, r.PostForm.Get("password"))
	switch {
	case err == nil:
		s.auth.SetCookie(w, r, token)
		http.Redirect(w, r, next, http.StatusSeeOther)
	case errors.Is(err, auth.ErrNotSet):
		s.render(w, r, http.StatusForbidden, views.Login(false, next, "", ""))
	case errors.Is(err, auth.ErrWait):
		s.render(w, r, http.StatusTooManyRequests, views.Login(true, next, name, "Too many attempts. Wait a minute, then try again."))
	case errors.Is(err, auth.ErrWrong):
		s.log.Warn("wrong name or password", "from", s.auth.From(r))
		s.render(w, r, http.StatusUnauthorized, views.Login(true, next, name, "That name or password isn't right."))
	default:
		s.fail(w, err)
	}
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if err := s.auth.Logout(w, r); err != nil {
		s.fail(w, err)
		return
	}
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// signedOut reports whether a page that is still open has been signed out in the meantime.
func (s *Server) signedOut(r *http.Request) bool {
	if !s.cfg.Auth {
		return false
	}
	_, ok, err := s.auth.Who(r)
	return err == nil && !ok
}

func (s *Server) render(w http.ResponseWriter, r *http.Request, code int, c templ.Component) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	ck, err := r.Cookie("theme") // light unless someone chose otherwise
	if err := c.Render(views.WithTheme(r.Context(), err == nil && ck.Value == "dark"), w); err != nil && !errors.Is(err, context.Canceled) {
		s.log.Warn("render", "err", err)
	}
}
