// Package auth lets users sign in to the web page.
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

	"clipvault/internal/store"
)

const (
	MinLength  = 10
	Lifetime   = 30 * 24 * time.Hour // since the last visit
	cookie     = "clipvault_session"
	freeTries  = 5
	longestBan = time.Minute
	longest    = 1024 // bytes of password
)

var (
	ErrWrong  = errors.New("wrong name or password")
	ErrWait   = errors.New("too many attempts, wait a minute")
	ErrShort  = fmt.Errorf("use a password of at least %d characters", MinLength)
	ErrLong   = errors.New("that password is too long")
	ErrName   = errors.New("use a name of letters, digits and . _ @ + - only, up to 60 characters")
	ErrNotSet = errors.New("there are no users yet")

	rounds = 600_000 // of PBKDF2-SHA256; lowered in tests
)

type Auth struct {
	Tunnel string // host name or address of cloudflared, which says who a visitor really is

	store *store.Store
	mu    sync.Mutex
	tries map[string]*tries
	busy  chan struct{} // hashing is slow on purpose: do few at a time
}

type tries struct {
	failed int
	until  time.Time
}

func New(s *store.Store) *Auth {
	return &Auth{store: s, tries: map[string]*tries{}, busy: make(chan struct{}, 2)}
}

// Name tidies a user name: capitals make no difference. It is "" for one that can't be used.
func Name(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if len(s) > 60 || strings.Trim(s, "abcdefghijklmnopqrstuvwxyz0123456789._@+-") != "" || strings.Trim(s, ".") == "" {
		return ""
	}
	return s
}

func hashPassword(pw string) (string, error) {
	if len([]rune(pw)) < MinLength {
		return "", ErrShort
	}
	if len(pw) > longest {
		return "", ErrLong
	}
	salt := make([]byte, 16)
	_, _ = rand.Read(salt)
	h, err := pbkdf2.Key(sha256.New, pw, salt, rounds, 32)
	if err != nil {
		return "", err
	}
	e := base64.RawStdEncoding
	return fmt.Sprintf("pbkdf2-sha256$%d$%s$%s", rounds, e.EncodeToString(salt), e.EncodeToString(h)), nil
}

// Add creates a user.
func (a *Auth) Add(ctx context.Context, name, pw string, admin bool) error {
	if name = Name(name); name == "" {
		return ErrName
	}
	h, err := hashPassword(pw)
	if err != nil {
		return err
	}
	return a.store.AddUser(ctx, store.User{Name: name, Hash: h, Admin: admin})
}

// SetPassword changes a user's password and signs them out everywhere.
func (a *Auth) SetPassword(ctx context.Context, name, pw string) error {
	h, err := hashPassword(pw)
	if err != nil {
		return err
	}
	return a.store.SetHash(ctx, Name(name), h)
}

// Ready reports whether there is anyone who could sign in.
func (a *Auth) Ready(ctx context.Context) (bool, error) {
	u, err := a.store.Users(ctx)
	return len(u) > 0, err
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

// Login checks the name and password and returns a session token.
func (a *Auth) Login(ctx context.Context, from, name, pw string) (string, error) {
	if err := a.Check(ctx, from, name, pw); err != nil {
		return "", err
	}
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	token := base64.RawURLEncoding.EncodeToString(b)
	return token, a.store.AddSession(ctx, hash(token), Name(name), time.Now().Add(Lifetime))
}

// Check returns nil when the name and password are right.
func (a *Auth) Check(ctx context.Context, from, name, pw string) error {
	if ok, err := a.Ready(ctx); err != nil {
		return err
	} else if !ok {
		return ErrNotSet
	}
	// Count the attempt before the slow part, so that many at once don't slip through.
	if !a.allow(from, time.Now()) {
		return ErrWait
	}
	if len(pw) > longest {
		return ErrWrong
	}
	select {
	case a.busy <- struct{}{}:
		defer func() { <-a.busy }()
	case <-ctx.Done():
		return ctx.Err()
	}
	u, err := a.store.User(ctx, Name(name))
	if errors.Is(err, store.ErrNotFound) {
		// Take as long as for a real user, so that names can't be found out.
		_, _ = pbkdf2.Key(sha256.New, pw, make([]byte, 16), rounds, 32)
		return ErrWrong
	}
	if err != nil {
		return err
	}
	if !matches(u.Hash, pw) {
		return ErrWrong
	}
	a.mu.Lock()
	delete(a.tries, from)
	a.mu.Unlock()
	return nil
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

// Who returns the user who made the request, and false if nobody is signed in.
func (a *Auth) Who(r *http.Request) (store.User, bool, error) {
	c, err := r.Cookie(cookie)
	if err != nil || c.Value == "" {
		return store.User{}, false, nil
	}
	h := hash(c.Value)
	u, until, err := a.store.Session(r.Context(), h)
	if errors.Is(err, store.ErrNotFound) {
		return store.User{}, false, nil
	}
	left := time.Until(until)
	if err != nil || left <= 0 {
		return store.User{}, false, err
	}
	if left < Lifetime-24*time.Hour { // extend at most once a day
		err = a.store.AddSession(r.Context(), h, u.Name, time.Now().Add(Lifetime))
	}
	return u, err == nil, err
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

// From is the address an attempt is counted against. Everyone who comes through the tunnel has
// the tunnel's address, so there Cloudflare's word is taken. Anyone else could make that up.
func (a *Auth) From(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip := net.ParseIP(host)
	if real := net.ParseIP(r.Header.Get("CF-Connecting-IP")); real != nil && a.isTunnel(r.Context(), ip) {
		ip = real
	}
	if ip == nil {
		return host
	}
	if ip.To4() == nil { // one home or server has a whole range of these
		return ip.Mask(net.CIDRMask(64, 128)).String()
	}
	return ip.String()
}

func (a *Auth) isTunnel(ctx context.Context, ip net.IP) bool {
	if a.Tunnel == "" || ip == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	addrs, _ := net.DefaultResolver.LookupIPAddr(ctx, a.Tunnel)
	for _, t := range addrs {
		if t.IP.Equal(ip) {
			return true
		}
	}
	return false
}
