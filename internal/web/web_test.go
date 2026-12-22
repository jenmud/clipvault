package web

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/starfederation/datastar-go/datastar"

	"clipvault/internal/auth"
	"clipvault/internal/config"
	"clipvault/internal/events"
	"clipvault/internal/health"
	"clipvault/internal/library"
	"clipvault/internal/purge"
	"clipvault/internal/recorder"
	"clipvault/internal/store"
)

func TestNothingWithoutPassword(t *testing.T) {
	ctx, root := context.Background(), t.TempDir()
	st, err := store.Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	clip := filepath.Join(root, "x.mp4")
	os.WriteFile(clip, []byte("secret video"), 0o644)
	st.Upsert(ctx, store.Clip{Path: clip, Device: "cam", Filename: "x.mp4", Size: 12, RecordedAt: time.Now(), ModTime: time.Now()})
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	b := events.NewBroker()
	door := auth.New(st)
	s := New(config.Config{Auth: true, WebhookToken: "tok", PageSize: 5, Retention: 336 * time.Hour}, st, b, purge.New(library.New(root, st.SomePaths), st, b, time.Hour, log), door,
		func() recorder.Status { return recorder.Status{} }, func() []health.Problem { return []health.Problem{{Title: "Drive <gone>"}} }, log)
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	do := func(method, path, cookie string, form url.Values, head ...string) (int, string, http.Header) {
		t.Helper()
		var body io.Reader
		if form != nil {
			body = strings.NewReader(form.Encode())
		}
		r, _ := http.NewRequest(method, srv.URL+path, body)
		if form != nil {
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		if cookie != "" {
			r.Header.Set("Cookie", cookie)
		}
		for i := 0; i < len(head); i += 2 {
			r.Header.Set(head[i], head[i+1])
		}
		res, err := c.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		out, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(out), res.Header
	}
	if _, body, _ := do("GET", "/login", "", nil); !strings.Contains(body, "clipvault password") {
		t.Error("no hint on how to set a password")
	}
	if err := door.SetPassword(ctx, "a long password"); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/", "/media/1", "/thumbs/1", "/faces/1", "/clips/1/tracks", "/clips/1/play", "/sse/live", "/devices/cam/more", "/nowhere", "//media/1", "/assets/../media/1", "/login/../media/1"} {
		code, body, _ := do("GET", p, "", nil)
		if code == 200 || strings.Contains(body, "secret") {
			t.Errorf("%s is open: %d %.80s", p, code, body)
		}
	}
	if code, _, _ := do("POST", "/clips/1/keep?on=1", "", nil); code != 401 {
		t.Errorf("keep: %d", code)
	}
	if code, _, h := do("GET", "/?seen=people", "", nil, "Accept", "text/html"); code != 303 || h.Get("Location") != "/login?next=%2F%3Fseen%3Dpeople" {
		t.Errorf("%d %s", code, h.Get("Location"))
	}
	if code, body, _ := do("GET", "/sse/live", "", nil, "Datastar-Request", "true"); code != 200 || !strings.Contains(body, "/login") || strings.Contains(body, "x.mp4") {
		t.Errorf("live: %d %.200s", code, body)
	}
	if code, _, _ := do("GET", "/healthz", "", nil); code != 200 {
		t.Error("healthz", code)
	}
	if code, _, _ := do("POST", "/api/webhooks/purge", "", nil, "Authorization", "Bearer nope"); code != 401 {
		t.Error("purge without its token", code)
	}
	if code, body, _ := do("POST", "/api/webhooks/purge", "", nil, "Authorization", "Bearer tok"); code != 200 || !strings.Contains(body, `"matched":0,`) {
		t.Error("purge webhook must work without signing in:", code, body)
	}

	if code, _, h := do("POST", "/login", "", url.Values{"password": {"nope"}}); code != 401 || h.Get("Set-Cookie") != "" {
		t.Error("wrong password", code)
	}
	if code, _, _ := do("POST", "/login", "", url.Values{"password": {"a long password"}}, "Sec-Fetch-Site", "cross-site"); code != 403 {
		t.Error("login from another site", code)
	}
	code, _, h := do("POST", "/login", "", url.Values{"password": {"a long password"}, "next": {"//evil.example"}})
	set := h.Get("Set-Cookie")
	if code != 303 || h.Get("Location") != "/" || !strings.Contains(set, "HttpOnly") || !strings.Contains(set, "SameSite=Lax") {
		t.Fatal(code, h)
	}
	ck, _, _ := strings.Cut(set, ";")
	if code, body, _ := do("GET", "/", ck, nil); code != 200 || !strings.Contains(body, "clip-1") || !strings.Contains(body, "Drive &lt;gone&gt;") {
		t.Error("signed in", code)
	}
	if _, body, _ := do("GET", "/media/1", ck, nil); body != "secret video" {
		t.Error("media", body)
	}
	if code, _, _ := do("POST", "/clips/1/keep?on=1", ck, nil, "Origin", "http://evil.example"); code != 403 {
		t.Error("keep from another site", code)
	}
	if code, body, _ := do("POST", "/clips/1/keep?on=1", ck, nil, "Origin", srv.URL); code != 200 || !strings.Contains(body, "keep?on=0") {
		t.Error("keep", code, body)
	}
	if x, _ := st.Get(ctx, 1); !x.Kept {
		t.Error("not kept")
	}
	do("POST", "/logout", ck, nil)
	if code, _, _ := do("GET", "/media/1", ck, nil); code == 200 {
		t.Error("still signed in after signing out")
	}
}

// An older clip copied in must not jump ahead of newer ones on open pages.
func TestOlderClipArrives(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	add := func(name string, ago time.Duration) int64 {
		id, err := st.Upsert(ctx, store.Clip{Path: "/r/" + name, Device: "cam", Filename: name, RecordedAt: time.Now().Add(-ago), ModTime: time.Now()})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	add("a", 3*time.Hour)
	add("b", time.Hour)
	s := &Server{store: st, status: func() recorder.Status { return recorder.Status{} }, wrong: func() []health.Problem { return nil }}
	push := func(id int64) string {
		w := httptest.NewRecorder()
		if err := s.pushAdded(ctx, datastar.NewSSE(w, httptest.NewRequest("GET", "/", nil)), store.Everything, []int64{id}); err != nil {
			t.Fatal(err)
		}
		return w.Body.String()
	}
	if out := push(add("old", 2*time.Hour)); strings.Contains(out, "mode prepend") || !strings.Contains(out, `id="library"`) {
		t.Error("an older clip went to the top")
	}
	if out := push(add("new", 0)); !strings.Contains(out, "mode prepend") {
		t.Error("a new clip didn't go to the top")
	}
}
