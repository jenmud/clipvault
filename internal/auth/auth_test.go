package auth

import (
	"context"
	"errors"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"clipvault/internal/store"
)

func TestLogin(t *testing.T) {
	rounds = 1000
	ctx := context.Background()
	db, err := store.Open(filepath.Join(t.TempDir(), "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	a := New(db)
	if _, err := a.Login(ctx, "x", "admin", ""); err != ErrNotSet {
		t.Errorf("without a password: %v", err)
	}
	if a.Add(ctx, "admin", "short", true) == nil {
		t.Error("short password accepted")
	}
	if err := a.Add(ctx, " Admin", "correct horse battery", true); err != nil {
		t.Fatal(err)
	}
	u, _ := db.User(ctx, "admin")
	stored := u.Hash
	if !matches(stored, "correct horse battery") || matches(stored, "correct horse batterY") || matches("", "") || matches("pbkdf2-sha256$1$$", "") {
		t.Error("password check is wrong")
	}
	token, err := a.Login(ctx, "home", "ADMIN", "correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	valid := func(tok string) bool {
		r := httptest.NewRequest("GET", "/", nil)
		r.Header.Set("Cookie", cookie+"="+tok)
		_, ok, err := a.Who(r)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if !valid(token) || valid(token+"x") || valid("") || valid(hash(token)) {
		t.Error("session check is wrong")
	}
	if err := db.AddSession(ctx, hash(token), "admin", time.Now().Add(-time.Second)); err != nil || valid(token) {
		t.Error("an expired session still works")
	}

	// Guessing, many at a time, gets only the free tries. Others can still sign in.
	var wg sync.WaitGroup
	var mu sync.Mutex
	got := map[error]int{}
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := a.Login(ctx, "attacker", "admin", "guess")
			mu.Lock()
			got[err]++
			mu.Unlock()
		}()
	}
	wg.Wait()
	if got[ErrWrong] != freeTries || got[ErrWait] != 50-freeTries {
		t.Errorf("%v", got)
	}
	if _, err := a.Login(ctx, "attacker", "admin", "correct horse battery"); err != ErrWait {
		t.Errorf("while banned: %v", err)
	}
	token, err = a.Login(ctx, "home", "ADMIN", "correct horse battery")
	if err != nil || !valid(token) {
		t.Fatal(err)
	}
	if err := a.SetPassword(ctx, "admin", "another password"); err != nil || valid(token) {
		t.Error("a new password must sign that user out")
	}
}

func TestNext(t *testing.T) {
	for in, want := range map[string]string{"/?seen=people&cam=x": "/?seen=people&cam=x", "": "/", "https://evil.example": "/", "//evil.example": "/", "/\\evil.example": "/", "javascript:alert(1)": "/", "/\t/evil.example": "/"} {
		if got := Next(in); got != want {
			t.Errorf("%q: %q", in, got)
		}
	}
}

func TestUsers(t *testing.T) {
	rounds = 1000
	ctx := context.Background()
	db, err := store.Open(filepath.Join(t.TempDir(), "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	a := New(db)
	for _, bad := range []string{"", " ", "two words", "<b>", "é", "..", "a/b"} {
		if err := a.Add(ctx, bad, "a long password", false); err != ErrName {
			t.Errorf("name %q: %v", bad, err)
		}
	}
	if err := errors.Join(a.Add(ctx, "ann", "ann's password", true), a.Add(ctx, "bob@example.com", "bob's password", false)); err != nil {
		t.Fatal(err)
	}
	if err := a.Add(ctx, "Ann", "someone else's", false); !errors.Is(err, store.ErrUserExists) {
		t.Errorf("same name twice: %v", err)
	}
	if _, err := a.Login(ctx, "x", "ann", "bob's password"); err != ErrWrong {
		t.Errorf("someone else's password: %v", err)
	}
	if _, err := a.Login(ctx, "x", "nobody", "bob's password"); err != ErrWrong {
		t.Errorf("unknown name: %v", err)
	}
	in := func(name, pw string) (string, func() bool) {
		tok, err := a.Login(ctx, name, name, pw)
		if err != nil {
			t.Fatal(name, err)
		}
		return tok, func() bool {
			r := httptest.NewRequest("GET", "/", nil)
			r.Header.Set("Cookie", cookie+"="+tok)
			u, ok, err := a.Who(r)
			return err == nil && ok && u.Name == name
		}
	}
	_, ann := in("ann", "ann's password")
	tok, bob := in("bob@example.com", "bob's password")
	if !ann() || !bob() {
		t.Fatal("not signed in")
	}
	if err := a.SetPassword(ctx, "ann", "ann's new password"); err != nil || ann() || !bob() {
		t.Error("a new password must sign out that user and nobody else", err)
	}
	if err := db.RemoveUser(ctx, "ann"); err != store.ErrLastAdmin {
		t.Errorf("removing the last admin: %v", err)
	}
	if err := db.RemoveUser(ctx, "bob@example.com"); err != nil || bob() {
		t.Error("someone removed is still signed in", err)
	}
	// The same name again is a new user: old sign-ins stay dead.
	if err := a.Add(ctx, "bob@example.com", "bob's password", false); err != nil || bob() {
		t.Error("an old sign-in came back", err)
	}
	// Removed at the very moment of signing in.
	_ = db.RemoveUser(ctx, "bob@example.com")
	if err := db.AddSession(ctx, hash(tok), "bob@example.com", time.Now().Add(time.Hour)); err != nil || bob() {
		t.Error("signed in without a user", err)
	}
	if err := db.RemoveUser(ctx, "bob@example.com"); err != store.ErrNotFound {
		t.Errorf("removing nobody: %v", err)
	}
}

func TestFrom(t *testing.T) {
	r := httptest.NewRequest("POST", "/login", nil)
	r.RemoteAddr = "127.0.0.1:5000"
	r.Header.Set("CF-Connecting-IP", "203.0.113.9")
	a := New(nil)
	if got := a.From(r); got != "127.0.0.1" {
		t.Error("believed a header without a tunnel:", got)
	}
	a.Tunnel = "127.0.0.1"
	if got := a.From(r); got != "203.0.113.9" {
		t.Error("through the tunnel:", got)
	}
	r.RemoteAddr = "192.0.2.1:5000"
	if got := a.From(r); got != "192.0.2.1" {
		t.Error("believed a header from someone else:", got)
	}
	r.RemoteAddr = "[2001:db8:1:2:3::4]:5000"
	if got := a.From(r); got != "2001:db8:1:2::" {
		t.Error("IPv6:", got)
	}
}
