package auth

import (
	"context"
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
	if _, err := a.Login(ctx, "x", ""); err != ErrNotSet {
		t.Errorf("without a password: %v", err)
	}
	if a.SetPassword(ctx, "short") == nil {
		t.Error("short password accepted")
	}
	if err := a.SetPassword(ctx, "correct horse battery"); err != nil {
		t.Fatal(err)
	}
	stored, _ := db.Setting(ctx, setting)
	if !matches(stored, "correct horse battery") || matches(stored, "correct horse batterY") || matches("", "") || matches("pbkdf2-sha256$1$$", "") {
		t.Error("password check is wrong")
	}
	token, err := a.Login(ctx, "home", "correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	valid := func(tok string) bool {
		r := httptest.NewRequest("GET", "/", nil)
		r.Header.Set("Cookie", cookie+"="+tok)
		ok, err := a.Valid(r)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if !valid(token) || valid(token+"x") || valid("") || valid(hash(token)) {
		t.Error("session check is wrong")
	}
	if err := db.AddSession(ctx, hash(token), time.Now().Add(-time.Second)); err != nil || valid(token) {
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
			_, err := a.Login(ctx, "attacker", "guess")
			mu.Lock()
			got[err]++
			mu.Unlock()
		}()
	}
	wg.Wait()
	if got[ErrWrong] != freeTries || got[ErrWait] != 50-freeTries {
		t.Errorf("%v", got)
	}
	if _, err := a.Login(ctx, "attacker", "correct horse battery"); err != ErrWait {
		t.Errorf("while banned: %v", err)
	}
	token, err = a.Login(ctx, "home", "correct horse battery")
	if err != nil || !valid(token) {
		t.Fatal(err)
	}
	if err := a.SetPassword(ctx, "another password"); err != nil || valid(token) {
		t.Error("a new password must sign everyone out")
	}
}

func TestNext(t *testing.T) {
	for in, want := range map[string]string{"/?seen=people&cam=x": "/?seen=people&cam=x", "": "/", "https://evil.example": "/", "//evil.example": "/", "/\\evil.example": "/", "javascript:alert(1)": "/", "/\t/evil.example": "/"} {
		if got := Next(in); got != want {
			t.Errorf("%q: %q", in, got)
		}
	}
}
