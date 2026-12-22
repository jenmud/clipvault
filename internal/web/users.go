package web

import (
	"context"
	"errors"
	"net/http"

	"clipvault/internal/auth"
	"clipvault/internal/store"
	"clipvault/internal/web/views"
)

type userKey struct{}

// user is who made the request. With sign-in turned off everyone may do everything.
func (s *Server) user(ctx context.Context) store.User {
	if !s.cfg.Auth {
		return store.User{Admin: true}
	}
	u, _ := ctx.Value(userKey{}).(store.User)
	return u
}

// admin keeps everyone but admins out.
func (s *Server) admin(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.user(r.Context()).Admin {
			http.Error(w, "only an admin can do this", http.StatusForbidden)
			return
		}
		next(w, r)
	}
}

// accounts hides the pages about users when nobody signs in.
func (s *Server) accounts(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.cfg.Auth {
			http.NotFound(w, r)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 8<<10)
		if err := r.ParseForm(); err != nil {
			http.Error(w, "unreadable form", http.StatusBadRequest)
			return
		}
		next(w, r)
	}
}

func (s *Server) usersPage(w http.ResponseWriter, r *http.Request) {
	done := map[string]string{"added": "User added.", "removed": "User removed and signed out.", "password": "Password changed."}
	s.showUsers(w, r, http.StatusOK, done[r.URL.Query().Get("done")], "")
}

func (s *Server) showUsers(w http.ResponseWriter, r *http.Request, code int, done, problem string) {
	me := s.user(r.Context())
	var list []store.User
	if me.Admin {
		var err error
		if list, err = s.store.Users(r.Context()); err != nil {
			s.fail(w, err)
			return
		}
	}
	s.render(w, r, code, views.Users(me, list, done, problem))
}

// userDone goes back to the page, or says there what went wrong.
func (s *Server) userDone(w http.ResponseWriter, r *http.Request, done string, err error) {
	code := http.StatusBadRequest
	switch {
	case err == nil:
		http.Redirect(w, r, "/users?done="+done, http.StatusSeeOther)
		return
	case errors.Is(err, store.ErrNotFound):
		s.showUsers(w, r, http.StatusNotFound, "", "That user no longer exists.")
		return
	case errors.Is(err, store.ErrUserExists), errors.Is(err, store.ErrLastAdmin):
		code = http.StatusConflict
	case errors.Is(err, auth.ErrWait):
		code = http.StatusTooManyRequests
	case errors.Is(err, auth.ErrShort), errors.Is(err, auth.ErrLong), errors.Is(err, auth.ErrName), errors.Is(err, errCurrent), errors.Is(err, errSelf):
	default:
		s.fail(w, err)
		return
	}
	s.showUsers(w, r, code, "", "Nothing was changed: "+err.Error()+".")
}

var (
	errCurrent = errors.New("your current password isn't right")
	errSelf    = errors.New("you can't remove yourself; ask another admin")
)

func (s *Server) addUser(w http.ResponseWriter, r *http.Request) {
	name := r.PostForm.Get("name")
	err := s.auth.Add(r.Context(), name, r.PostForm.Get("password"), r.PostForm.Get("admin") == "1")
	if err == nil {
		s.log.Info("user added", "name", auth.Name(name), "by", s.user(r.Context()).Name)
	}
	s.userDone(w, r, "added", err)
}

func (s *Server) removeUser(w http.ResponseWriter, r *http.Request) {
	name, me := r.PostForm.Get("name"), s.user(r.Context()).Name
	if name == me {
		s.userDone(w, r, "", errSelf)
		return
	}
	err := s.store.RemoveUser(r.Context(), name)
	if err == nil {
		s.log.Info("user removed", "name", name, "by", me)
	}
	s.userDone(w, r, "removed", err)
}

// resetPassword is an admin giving someone else a new password.
func (s *Server) resetPassword(w http.ResponseWriter, r *http.Request) {
	name, me := r.PostForm.Get("name"), s.user(r.Context()).Name
	if name == me { // that way asks for the current one
		http.Error(w, "use the form for your own password", http.StatusBadRequest)
		return
	}
	err := s.auth.SetPassword(r.Context(), name, r.PostForm.Get("password"))
	if err == nil {
		s.log.Info("password changed", "name", name, "by", me)
	}
	s.userDone(w, r, "password", err)
}

// ownPassword asks for the current one too, so a page left open can't be used to take over the account.
func (s *Server) ownPassword(w http.ResponseWriter, r *http.Request) {
	ctx, me, from, pw := r.Context(), s.user(r.Context()).Name, s.auth.From(r), r.PostForm.Get("password")
	err := s.auth.Check(ctx, from, me, r.PostForm.Get("current"))
	if errors.Is(err, auth.ErrWrong) {
		err = errCurrent
	}
	if err == nil {
		err = s.auth.SetPassword(ctx, me, pw)
	}
	if err != nil {
		s.userDone(w, r, "", err)
		return
	}
	// The new password signed them out everywhere, here included.
	token, err := s.auth.Login(ctx, from, me, pw)
	if err == nil {
		s.auth.SetCookie(w, r, token)
	}
	s.userDone(w, r, "password", err)
}
