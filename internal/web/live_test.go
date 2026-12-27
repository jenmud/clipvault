package web

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"clipvault/internal/auth"
	"clipvault/internal/config"
	"clipvault/internal/events"
	"clipvault/internal/health"
	"clipvault/internal/nest"
	"clipvault/internal/recorder"
	"clipvault/internal/store"
)

type fakeLive struct {
	stopped   string
	recording bool
}

func (f *fakeLive) LiveCameras() []recorder.LiveCamera {
	return []recorder.LiveCamera{{Key: "front_door", Name: "Front <Door>", OK: true}, {Key: "yard", Name: "Yard"}}
}
func (f *fakeLive) StartLive(_ context.Context, cam, offer string) (string, string, error) {
	switch cam {
	case "front_door":
		return "answer to " + offer, "s1", nil
	case "busy":
		return "", "", &nest.APIError{Code: 429}
	case "broken":
		return "", "", errors.New("no luck")
	}
	return "", "", recorder.ErrNoCamera
}
func (f *fakeLive) ExtendLive(_ context.Context, _, session string) (string, error) {
	return session + "+", nil
}
func (f *fakeLive) SetRecording(on bool) { f.recording = on }
func (f *fakeLive) StopLive(ctx context.Context, _, session string) error {
	f.stopped = session
	return ctx.Err()
}

func TestLive(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	server := func(password bool) *Server {
		return New(config.Config{Auth: password, PageSize: 5}, st, events.NewBroker(), nil, auth.New(st),
			func() recorder.Status { return recorder.Status{} }, func() []health.Problem { return nil }, slog.New(slog.NewTextHandler(io.Discard, nil)))
	}
	do := func(s *Server, ctx context.Context, method, path, body string, head ...string) (int, string) {
		r := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(ctx)
		for i := 0; i < len(head); i += 2 {
			r.Header.Set(head[i], head[i+1])
		}
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}
	ctx, f := context.Background(), &fakeLive{}

	locked := server(true)
	locked.Live = f
	for _, step := range []string{"start", "extend", "stop"} {
		if code, _ := do(locked, ctx, "POST", "/live/front_door/"+step, `{"offer":"o","session":"x"}`); code != 401 {
			t.Errorf("%s without signing in: %d", step, code)
		}
	}
	if f.stopped != "" {
		t.Error("stopped a session without signing in")
	}

	s := server(false)
	if _, body := do(s, ctx, "GET", "/", ""); strings.Contains(body, "data-live=") {
		t.Error("live buttons without Nest")
	}
	if code, _ := do(s, ctx, "POST", "/live/front_door/start", `{"offer":"o"}`); code != 404 {
		t.Error("live without Nest", code)
	}
	s.Live = f
	if _, body := do(s, ctx, "GET", "/", ""); !strings.Contains(body, `data-live="front_door" data-name="Front &lt;Door&gt;"`) || strings.Contains(body, `data-live="yard"`) {
		t.Error("buttons")
	}
	if _, body := do(s, ctx, "GET", "/", ""); strings.Count(body, "No activity from this camera yet") != 2 || !strings.Contains(body, `id="dev-yard"`) {
		t.Error("cameras without clips aren't listed")
	}
	if _, body := do(s, ctx, "GET", "/?seen=people", ""); strings.Contains(body, "No activity from this camera yet") {
		t.Error("empty cameras in a filtered view")
	}
	if code, _ := do(s, ctx, "POST", "/live/front_door/start", `{"offer":"o"}`, "Sec-Fetch-Site", "cross-site"); code != 403 {
		t.Error("from another site", code)
	}
	for _, c := range []struct {
		path, body string
		code       int
		want       string
	}{
		{"front_door/start", `{"offer":"o"}`, 200, `{"answer":"answer to o","session":"s1"}`},
		{"front_door/start", `{}`, 400, "unreadable"},
		{"front_door/start", `nonsense`, 400, "unreadable"},
		{"nowhere/start", `{"offer":"o"}`, 404, "can't be watched"},
		{"busy/start", `{"offer":"o"}`, 429, "Wait a minute"},
		{"broken/start", `{"offer":"o"}`, 502, "no luck"},
		{"front_door/extend", `{"session":"s1"}`, 200, `{"session":"s1+"}`},
	} {
		if code, body := do(s, ctx, "POST", "/live/"+c.path, c.body); code != c.code || !strings.Contains(body, c.want) {
			t.Errorf("%s %s: %d %s", c.path, c.body, code, body)
		}
	}
	gone, cancel := context.WithCancel(ctx) // the page was closed
	cancel()
	if code, _ := do(s, gone, "POST", "/live/front_door/stop", `{"session":"s1"}`); code != 200 || f.stopped != "s1" {
		t.Error("stop", code, f.stopped)
	}
}

func TestRecordingSwitch(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	f, ctx := &fakeLive{}, context.Background()
	state := recorder.Listening
	s := New(config.Config{Auth: true, PageSize: 5}, st, events.NewBroker(), nil, auth.New(st),
		func() recorder.Status { return recorder.Status{State: state, On: f.recording, Cameras: 2} },
		func() []health.Problem { return nil }, slog.New(slog.NewTextHandler(io.Discard, nil)))
	s.Live = f
	as := func(u store.User, h http.HandlerFunc, method, path string) (int, string) {
		w := httptest.NewRecorder()
		h(w, httptest.NewRequest(method, path, nil).WithContext(context.WithValue(ctx, userKey{}, u)))
		return w.Code, w.Body.String()
	}
	admin, guest := store.User{Name: "a", Admin: true}, store.User{Name: "g"}
	flip := s.admin(s.recording)

	if _, body := as(admin, s.home, "GET", "/"); !strings.Contains(body, `aria-checked="false"`) || !strings.Contains(body, "Recording is off") {
		t.Error("not shown as off")
	}
	if code, _ := as(guest, flip, "POST", "/recording?on=1"); code != 403 || f.recording {
		t.Error("someone who is no admin switched it", code)
	}
	if _, body := as(guest, s.home, "GET", "/"); strings.Contains(body, "/recording?on=") || !strings.Contains(body, "Recording is off") {
		t.Error("the page of someone who is no admin")
	}
	if code, _ := as(admin, flip, "POST", "/recording"); code != 400 {
		t.Error("without a choice", code)
	}
	for _, on := range []string{"1", "0", "1"} {
		if code, _ := as(admin, flip, "POST", "/recording?on="+on); code != 204 || f.recording != (on == "1") {
			t.Error("switching to", on, code)
		}
		if v, _ := st.Setting(ctx, recorder.Setting); v != on {
			t.Errorf("saved %q, want %q", v, on)
		}
	}
	if _, body := as(admin, s.home, "GET", "/"); !strings.Contains(body, `aria-checked="true"`) || !strings.Contains(body, "Listening to 2 cameras") {
		t.Error("not shown as on")
	}
	state = recorder.Off // no Nest settings: nothing to switch
	if _, body := as(admin, s.home, "GET", "/"); strings.Contains(body, "/recording?on=") {
		t.Error("a switch without cameras")
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest("POST", "/recording?on=0", nil))
	if w.Code != 401 || !f.recording {
		t.Error("switched without signing in", w.Code)
	}
}
