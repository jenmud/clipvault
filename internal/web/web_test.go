package web

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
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
	"clipvault/internal/vision"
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
	if err := errors.Join(door.Add(ctx, "admin", "a long password", true), door.Add(ctx, "guest", "guest password", false)); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/", "/media/1", "/thumbs/1", "/faces/1", "/clips/1/tracks", "/clips/1/play", "/sse/live", "/schedule", "/devices/cam/more", "/nowhere", "//media/1", "/assets/../media/1", "/login/../media/1"} {
		code, body, _ := do("GET", p, "", nil)
		if code == 200 || strings.Contains(body, "secret") {
			t.Errorf("%s is open: %d %.80s", p, code, body)
		}
	}
	if code, _, _ := do("POST", "/clips/1/keep?on=1", "", nil); code != 401 {
		t.Errorf("keep: %d", code)
	}
	if code, _, _ := do("POST", "/clips/1/delete", "", nil); code != 401 {
		t.Errorf("delete: %d", code)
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

	if code, _, h := do("POST", "/login", "", url.Values{"name": {"admin"}, "password": {"nope"}}); code != 401 || h.Get("Set-Cookie") != "" {
		t.Error("wrong password", code)
	}
	if code, _, _ := do("POST", "/login", "", url.Values{"name": {"admin"}, "password": {"a long password"}}, "Sec-Fetch-Site", "cross-site"); code != 403 {
		t.Error("login from another site", code)
	}
	code, _, h := do("POST", "/login", "", url.Values{"name": {"admin"}, "password": {"a long password"}, "next": {"//evil.example"}})
	set := h.Get("Set-Cookie")
	if code != 303 || h.Get("Location") != "/" || !strings.Contains(set, "HttpOnly") || !strings.Contains(set, "SameSite=Lax") {
		t.Fatal(code, h)
	}
	ck, _, _ := strings.Cut(set, ";")
	if code, body, _ := do("GET", "/", ck, nil); code != 200 || !strings.Contains(body, "clip-1") || !strings.Contains(body, "Drive &lt;gone&gt;") {
		t.Error("signed in", code)
	}
	r := vision.Result{People: 1, Tracks: []vision.Track{{Kind: vision.Person, Label: "person", Picture: []byte("someone"), Points: []vision.Point{{3, .1, .1, .2, .2}}}}}
	x, _ := st.Get(ctx, 1)
	if err := st.SaveSeen(ctx, vision.Clip{ID: 1, ModTime: x.ModTime}, r); err != nil {
		t.Fatal(err)
	}
	if code, body, _ := do("GET", "/sightings/1", "", nil); code != 401 || strings.Contains(body, "someone") {
		t.Error("pictures of people need a sign-in:", code)
	}
	if code, body, h := do("GET", "/sightings/1", ck, nil); code != 200 || body != "someone" || h.Get("Cache-Control") != "no-store" {
		t.Error("picture", code, body)
	}
	if _, body, _ := do("GET", "/?seen=people", ck, nil); !strings.Contains(body, `src="/sightings/1"`) || !strings.Contains(body, "/?seen=people:1&amp;cam=") {
		t.Error("the page doesn't offer the picture")
	}
	if _, body, _ := do("GET", "/?seen=people:1", ck, nil); !strings.Contains(body, "clip-1") || !strings.Contains(body, "Showing the videos of 1 picture") || !strings.Contains(body, "seen: &#39;people:1&#39;") {
		t.Error("the picked video isn't shown")
	}
	if _, body, _ := do("GET", "/?seen=people:99", ck, nil); strings.Contains(body, "clip-1") || !strings.Contains(body, "no longer here") {
		t.Error("a picture that is gone")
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
	if code, _, _ := do("POST", "/clips/1/delete", ck, nil, "Origin", "http://evil.example"); code != 403 {
		t.Error("delete from another site", code)
	}
	if _, body, _ := do("POST", "/clips/1/delete", ck, nil, "Origin", srv.URL); !strings.Contains(body, "Not deleted") {
		t.Error("deleting a kept clip:", body)
	}
	if _, err := os.Stat(clip); err != nil {
		t.Error("kept clip was deleted")
	}
	do("POST", "/clips/1/keep?on=0", ck, nil, "Origin", srv.URL)
	do("POST", "/clips/1/delete", "", nil)
	if _, err := os.Stat(clip); err != nil {
		t.Error("deleted without signing in")
	}
	if code, body, _ := do("POST", "/clips/1/delete", ck, nil, "Origin", srv.URL); code != 200 || !strings.Contains(body, "Clip deleted") {
		t.Error("delete", code, body)
	}
	if _, err := os.Stat(clip); !os.IsNotExist(err) {
		t.Error("the file is still there")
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

// Someone may open a clip before it has been searched. Its boxes must turn up all the same.
func TestBoxesArriveLater(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	mod := time.Now()
	id, err := st.Upsert(ctx, store.Clip{Path: "/r/a", Device: "cam", Filename: "a_motion.mp4", Duration: 4 * time.Second, RecordedAt: mod, ModTime: mod})
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{cfg: config.Config{Vision: true}, store: st,
		status: func() recorder.Status { return recorder.Status{} }, wrong: func() []health.Problem { return nil }}
	play := func() string {
		w, r := httptest.NewRecorder(), httptest.NewRequest("GET", "/clips/1/play", nil)
		r.SetPathValue("id", "1")
		s.play(w, r)
		return w.Body.String()
	}
	if out := play(); !strings.Contains(out, "Not searched") || !strings.Contains(out, openBoxes) {
		t.Errorf("before: %s", out)
	}
	dog := vision.Track{Kind: vision.Animal, Label: "dog", Points: []vision.Point{{0, .1, .1, .2, .2}, {1, .2, .1, .2, .2}}}
	if err := st.SaveSeen(ctx, vision.Clip{ID: id, ModTime: mod}, vision.Result{Tracks: []vision.Track{dog}}); err != nil {
		t.Fatal(err)
	}
	if out := play(); !strings.Contains(out, "Dog") || !strings.Contains(out, `left: 0.00%; width: max(25.00%, 6px)`) || !strings.Contains(out, openBoxes) {
		t.Errorf("opened again: %s", out)
	}
	// Also when the page is filtered to something this clip doesn't have.
	for _, f := range []store.Filter{store.Everything, store.People} {
		w := httptest.NewRecorder()
		if err := s.pushUpdated(ctx, datastar.NewSSE(w, httptest.NewRequest("GET", "/", nil)), f, []int64{id}); err != nil {
			t.Fatal(err)
		}
		if out := w.Body.String(); !strings.Contains(out, "player-found") || !strings.Contains(out, "Dog") || !strings.Contains(out, drawBoxes) {
			t.Errorf("while open, showing %q: %s", f, out)
		}
	}
}

func TestUsersPage(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	b, door := events.NewBroker(), auth.New(st)
	st.Upsert(ctx, store.Clip{Path: "/x/a.mp4", Device: "cam", Filename: "a.mp4", RecordedAt: time.Now(), ModTime: time.Now()})
	if err := errors.Join(door.Add(ctx, "ann", "ann's password", true), door.Add(ctx, "bob", "bob's password", false)); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(New(config.Config{Auth: true, PageSize: 5}, st, b, purge.New(library.New(t.TempDir(), st.SomePaths), st, b, time.Hour, log), door,
		func() recorder.Status { return recorder.Status{} }, func() []health.Problem { return nil }, log).Handler())
	defer srv.Close()
	browser := func(name, pw string) func(method, path string, kv ...string) (int, string) {
		jar, _ := cookiejar.New(nil)
		c := &http.Client{Jar: jar}
		do := func(method, path string, kv ...string) (int, string) {
			t.Helper()
			form := url.Values{}
			for i := 0; i < len(kv); i += 2 {
				form.Set(kv[i], kv[i+1])
			}
			r, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(form.Encode()))
			r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			res, err := c.Do(r)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			out, _ := io.ReadAll(res.Body)
			return res.StatusCode, string(out)
		}
		if code, body := do("POST", "/login", "name", name, "password", pw); code != 200 || strings.Contains(body, "Sign in ·") {
			t.Fatalf("%s can't sign in: %d", name, code)
		}
		return do
	}
	ann, bob := browser("ann", "ann's password"), browser("bob", "bob's password")

	// Someone who isn't an admin only watches.
	for _, p := range []string{"/users/add", "/users/remove", "/users/reset", "/clips/1/keep?on=1", "/clips/1/delete", "/clips/delete", "/schedule", "/schedule/run"} {
		if code, _ := bob("POST", p, "name", "ann", "password", "taken over now"); code != 403 {
			t.Errorf("bob may use %s: %d", p, code)
		}
	}
	if _, body := bob("GET", "/users"); strings.Contains(body, "Add a user") || strings.Contains(body, ">ann<") {
		t.Error("bob sees the other users")
	}
	if code, _ := bob("GET", "/schedule"); code != 403 {
		t.Error("bob sees the schedule", code)
	}
	if _, body := bob("GET", "/"); strings.Contains(body, "btn-select") || strings.Contains(body, "/schedule") {
		t.Error("bob is offered what only admins may do")
	}
	if _, body := bob("GET", "/clips/1/play"); !strings.Contains(body, "player-video") || strings.Contains(body, "btn-delete") || strings.Contains(body, "btn-keep") {
		t.Error("bob's player")
	}
	if _, body := ann("GET", "/clips/1/play"); !strings.Contains(body, "btn-delete") || !strings.Contains(body, "btn-keep") {
		t.Error("ann's player")
	}

	if code, body := ann("POST", "/users/add", "name", "Carol", "password", "carol's password"); code != 200 || !strings.Contains(body, "User added") || !strings.Contains(body, "Remove carol") {
		t.Error("add", code)
	}
	if code, _ := ann("POST", "/users/add", "name", "carol", "password", "carol's password"); code != 409 {
		t.Error("add twice", code)
	}
	if code, body := ann("POST", "/users/add", "name", "dave", "password", "short"); code != 400 || !strings.Contains(body, "at least 10") {
		t.Error("short password", code)
	}
	if code, _ := ann("POST", "/users/remove", "name", "ann"); code != 400 {
		t.Error("removing yourself", code)
	}
	if code, _ := bob("POST", "/users/password", "current", "wrong", "password", "bob's new password"); code != 400 {
		t.Error("own password without the current one", code)
	}
	if code, body := bob("POST", "/users/password", "current", "bob's password", "password", "bob's new password"); code != 200 || !strings.Contains(body, "Password changed") {
		t.Error("own password", code)
	}
	if code, _ := ann("POST", "/users/reset", "name", "bob", "password", "from the admin"); code != 200 {
		t.Error("reset", code)
	}
	if code, _ := bob("GET", "/"); code != 401 {
		t.Error("bob is still signed in after a reset")
	}
	bob = browser("bob", "from the admin")
	if code, _ := ann("POST", "/users/remove", "name", "bob"); code != 200 {
		t.Error("remove", code)
	}
	if code, body := bob("GET", "/media/1"); code != 401 {
		t.Error("bob is still in after being removed", code, body)
	}
}

func TestHTTPSThroughTunnel(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	st, err := store.Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	b := events.NewBroker()
	try := func(tunnel, method, proto string) *httptest.ResponseRecorder {
		s := New(config.Config{Auth: true, Tunnel: tunnel}, st, b, purge.New(library.New(t.TempDir(), st.SomePaths), st, b, time.Hour, log), auth.New(st),
			func() recorder.Status { return recorder.Status{} }, func() []health.Problem { return nil }, log)
		r := httptest.NewRequest(method, "/login?next=/users", nil)
		r.Host = "clips.example"
		if proto != "" {
			r.Header.Set("X-Forwarded-Proto", proto)
		}
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		return w
	}
	if w := try("cloudflared", "GET", "http"); w.Code != 308 || w.Header().Get("Location") != "https://clips.example/login?next=/users" {
		t.Error("page over http:", w.Code, w.Header())
	}
	if w := try("cloudflared", "POST", "http"); w.Code != 403 {
		t.Error("password over http:", w.Code)
	}
	if w := try("cloudflared", "GET", "https"); w.Code != 200 || w.Header().Get("Strict-Transport-Security") == "" {
		t.Error("https:", w.Code, w.Header())
	}
	for _, x := range [][2]string{{"cloudflared", ""}, {"", "http"}, {"", ""}} { // at home, or behind another proxy
		if w := try(x[0], "GET", x[1]); w.Code != 200 || w.Header().Get("Strict-Transport-Security") != "" {
			t.Error(x, w.Code, w.Header())
		}
	}
}
