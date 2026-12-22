// Package auth protects the web page with one password.
package auth

import (
	"context"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	MinLength  = 10
	Lifetime   = 30 * 24 * time.Hour // since the last visit
	cookie     = "clipvault_session"
	setting    = "password"
	freeTries  = 5
	longestBan = time.Minute
)

var (
	ErrWrong  = errors.New("wrong password")
	ErrWait   = errors.New("too many attempts, wait a minute")
	ErrNotSet = errors.New("no password has been set")

	rounds = 600_000 // of PBKDF2-SHA256; lowered in tests
)

// Store keeps the password hash and the sessions.
type Store interface {
	Setting(ctx context.Context, key string) (string, error) // "" when unset
	SetSetting(ctx context.Context, key, value string) error
	AddSession(ctx context.Context, hash string, until time.Time) error
	Session(ctx context.Context, hash string) (until time.Time, err error) // zero when unknown
	EndSession(ctx context.Context, hash string) error
	EndSessions(ctx context.Context) error
}

type Auth struct {
	store Store
	mu    sync.Mutex
	tries map[string]*tries
	busy  chan struct{} // hashing is slow on purpose: do few at a time
}

type tries struct {
	failed int
	until  time.Time
}

func New(s Store) *Auth {
	return &Auth{store: s, tries: map[string]*tries{}, busy: make(chan struct{}, 2)}
}

// SetPassword stores a new password and signs everyone out.
func (a *Auth) SetPassword(ctx context.Context, pw string) error {
	if len([]rune(pw)) < MinLength {
		return fmt.Errorf("use at least %d characters", MinLength)
	}
	salt := make([]byte, 16)
	_, _ = rand.Read(salt)
	h, err := pbkdf2.Key(sha256.New, pw, salt, rounds, 32)
	if err != nil {
		return err
	}
	e := base64.RawStdEncoding
	if err := a.store.SetSetting(ctx, setting, fmt.Sprintf("pbkdf2-sha256$%d$%s$%s", rounds, e.EncodeToString(salt), e.EncodeToString(h))); err != nil {
		return err
	}
	return a.store.EndSessions(ctx)
}

func (a *Auth) HasPassword(ctx context.Context) (bool, error) {
	v, err := a.store.Setting(ctx, setting)
	return v != "", err
}

func matches(stored, pw string) bool {
	p := strings.Split(stored, "$")
	if len(p) != 4 || p[0] != "pbkdf2-sha256" {
		return false
	}
	n, err1 := strconv.Atoi(p[1])
	salt, err2 := base64.RawStdEncoding.DecodeString(p[2])
	want, err3 := base64.RawStdEncoding.DecodeString(p[3])
	if err := errors.Join(err1, err2, err3); err != nil || n < 1 || len(want) == 0 {
		return false
	}
	got, err := pbkdf2.Key(sha256.New, pw, salt, n, len(want))
	return err == nil && subtle.ConstantTimeCompare(got, want) == 1
}

// Login checks the password and returns a session token.
func (a *Auth) Login(ctx context.Context, from, pw string) (string, error) {
	stored, err := a.store.Setting(ctx, setting)
	if err != nil {
		return "", err
	}
	if stored == "" {
		return "", ErrNotSet
	}
	// Count the attempt before the slow part, so that many at once don't slip through.
	if !a.allow(from, time.Now()) {
		return "", ErrWait
	}
	if len(pw) > 1024 {
		return "", ErrWrong
	}
	select {
	case a.busy <- struct{}{}:
		defer func() { <-a.busy }()
	case <-ctx.Done():
		return "", ctx.Err()
	}
	if !matches(stored, pw) {
		return "", ErrWrong
	}
	a.mu.Lock()
	delete(a.tries, from)
	a.mu.Unlock()
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	token := base64.RawURLEncoding.EncodeToString(b)
	return token, a.store.AddSession(ctx, hash(token), time.Now().Add(Lifetime))
}

func (a *Auth) allow(from string, now time.Time) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if len(a.tries) > 10_000 {
		for k, t := range a.tries {
			if now.After(t.until) {
				delete(a.tries, k)
			}
		}
	}
	t := a.tries[from]
	if t == nil {
		t = &tries{}
		a.tries[from] = t
	}
	if now.Before(t.until) {
		return false
	}
	if t.failed++; t.failed >= freeTries {
		t.until = now.Add(longestBan)
	}
	return true
}

// Only a hash of each token is stored, so a copy of the database can't be used to sign in.
func hash(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:])
}

// ---------- web ----------

// Valid reports whether the request comes from someone signed in.
func (a *Auth) Valid(r *http.Request) (bool, error) {
	c, err := r.Cookie(cookie)
	if err != nil || c.Value == "" {
		return false, nil
	}
	h := hash(c.Value)
	until, err := a.store.Session(r.Context(), h)
	left := time.Until(until)
	if err != nil || left <= 0 {
		return false, err
	}
	if left < Lifetime-24*time.Hour { // extend at most once a day
		err = a.store.AddSession(r.Context(), h, time.Now().Add(Lifetime))
	}
	return true, err
}

func (a *Auth) SetCookie(w http.ResponseWriter, r *http.Request, token string) {
	http.SetCookie(w, &http.Cookie{Name: cookie, Value: token, Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode,
		Secure: r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https", MaxAge: 400 * 24 * 3600}) // the server decides when it ends
}

func (a *Auth) Logout(w http.ResponseWriter, r *http.Request) error {
	http.SetCookie(w, &http.Cookie{Name: cookie, Path: "/", MaxAge: -1, HttpOnly: true, SameSite: http.SameSiteLaxMode})
	c, err := r.Cookie(cookie)
	if err != nil {
		return nil
	}
	return a.store.EndSession(r.Context(), hash(c.Value))
}

// SameOrigin reports whether a request that changes something came from ClipVault's own page.
func SameOrigin(r *http.Request) bool {
	switch r.Header.Get("Sec-Fetch-Site") {
	case "same-origin", "none":
		return true
	case "":
	default:
		return false
	}
	o := r.Header.Get("Origin") // browsers without Sec-Fetch-Site: old, or on plain http
	if o == "" {
		return true // not a browser
	}
	u, err := url.Parse(o)
	return err == nil && u.Host == r.Host
}

// Next returns where to go after signing in, and only ever somewhere on this site.
func Next(s string) string {
	u, err := url.Parse(s)
	if err != nil || u.IsAbs() || u.Host != "" || !strings.HasPrefix(s, "/") || strings.HasPrefix(s, "//") || strings.ContainsAny(s, "\\\r\n\t") {
		return "/"
	}
	return s
}

// From is the address an attempt is counted against.
func From(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}
