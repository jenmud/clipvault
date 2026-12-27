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
	"clipvault/internal/schedule"
	"clipvault/internal/store"
	"clipvault/internal/vision"
)

type site struct {
	*testing.T
	st   *store.Store
	s    *Server
	root string
	h    http.Handler
}

// newSite is a server without sign-in, so everyone is an admin.
func newSite(t *testing.T) *site {
	st, err := store.Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	log, b, root := slog.New(slog.NewTextHandler(io.Discard, nil)), events.NewBroker(), t.TempDir()
	s := New(config.Config{Vision: true, PageSize: 5, Retention: 336 * time.Hour, MinRetention: 24 * time.Hour}, st, b,
		purge.New(library.New(root, st.SomePaths), st, b, 24*time.Hour, log), auth.New(st),
		func() recorder.Status { return recorder.Status{} }, func() []health.Problem { return nil }, log)
	return &site{t, st, s, root, s.Handler()}
}

func (x *site) clip(name string, days int) int64 {
	x.Helper()
	p := filepath.Join(x.root, name)
	if err := os.WriteFile(p, []byte("0123456789"), 0o644); err != nil {
		x.Fatal(err)
	}
	id, err := x.st.Upsert(context.Background(), store.Clip{Path: p, Device: "cam", Filename: name, Size: 10, RecordedAt: time.Now().AddDate(0, 0, -days), ModTime: time.UnixMilli(1)})
	if err != nil {
		x.Fatal(err)
	}
	return id
}

func (x *site) exists(name string) bool {
	_, err := os.Stat(filepath.Join(x.root, name))
	return err == nil
}

func (x *site) do(method, path, kind, body string) (int, string) {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Content-Type", kind)
	w := httptest.NewRecorder()
	x.h.ServeHTTP(w, r)
	return w.Code, w.Body.String()
}

func (x *site) form(path string, v url.Values) (int, string) {
	return x.do("POST", path, "application/x-www-form-urlencoded", v.Encode())
}

func TestDeletePicked(t *testing.T) {
	x := newSite(t)
	a, b, kept, d := x.clip("a.mp4", 0), x.clip("b.mp4", 0), x.clip("kept.mp4", 0), x.clip("d.mp4", 0)
	if err := x.st.SetKept(context.Background(), kept, true); err != nil || a != 1 || b != 2 || kept != 3 || d != 4 {
		t.Fatal(err, a, b, kept, d)
	}
	ch, stop := x.s.broker.Subscribe()
	defer stop()
	code, body := x.do("POST", "/clips/delete", "application/json", `{"ids": [1, 3, 2]}`)
	if code != 200 || !strings.Contains(body, `"deleted":2`) || !strings.Contains(body, `"failed":1`) || !strings.Contains(body, "marked to be kept") {
		t.Error(code, body)
	}
	if x.exists("a.mp4") || x.exists("b.mp4") || !x.exists("kept.mp4") || !x.exists("d.mp4") {
		t.Error("the wrong files are gone")
	}
	if e := <-ch; e.Kind != events.Removed || len(e.IDs) != 2 || len(ch) != 0 {
		t.Errorf("open pages should hear of it once: %+v", e)
	}
	for _, bad := range []string{"", "{}", `{"ids": []}`, `{"ids": ["x"]}`} {
		if code, _ := x.do("POST", "/clips/delete", "application/json", bad); code != 400 {
			t.Errorf("%q: %d", bad, code)
		}
	}
}

func TestStillClipsAreHidden(t *testing.T) {
	x, ctx := newSite(t), context.Background()
	seen := func(id int64, r vision.Result) {
		if err := x.st.SaveSeen(ctx, vision.Clip{ID: id, ModTime: time.UnixMilli(1)}, r); err != nil {
			t.Fatal(err)
		}
	}
	x.clip("new_motion.mp4", 0) // 1: not searched yet
	seen(x.clip("still_motion.mp4", 0), vision.Result{})
	seen(x.clip("moving_motion.mp4", 0), vision.Result{Tracks: []vision.Track{{Kind: "motion", Label: "movement", Points: []vision.Point{{1, .1, .1, .2, .2}}}}})
	seen(x.clip("test_manual.mp4", 0), vision.Result{})
	seen(x.clip("gone_person.mp4", 0), vision.Result{})            // 5: Google saw someone, who left before the clip began
	seen(x.clip("20261227-081017_google.mp4", 0), vision.Result{}) // 6
	shows := func(page, want string) {
		t.Helper()
		_, body := x.do("GET", page, "", "")
		got := ""
		for _, id := range []string{"1", "2", "3", "4", "5", "6"} {
			if strings.Contains(body, `id="clip-`+id+`"`) {
				got += id
			}
		}
		if got != want {
			t.Errorf("%s shows %q, want %q", page, got, want)
		}
	}
	shows("/", "13456")
	if _, body := x.do("GET", "/", "", ""); !strings.Contains(body, "Google: person") || !strings.Contains(body, "From Google") {
		t.Error("the clip doesn't say what Google saw")
	}
	shows("/?seen=still", "2")
	shows("/?seen=google", "6")
	if _, body := x.do("GET", "/", "", ""); !strings.Contains(body, "1 clip without movement hidden") {
		t.Error("the page doesn't say that it hides something")
	}

	if _, body := x.do("GET", "/?seen=google", "", ""); strings.Contains(body, "Pictures of the") {
		t.Error("the page promises pictures of Google")
	}

	// It leaves an open page once the search is done, and joins the other one.
	push := func(f store.Filter, do func(context.Context, *datastar.ServerSentEventGenerator, store.Filter, []int64) error, id int64) string {
		w := httptest.NewRecorder()
		if err := do(ctx, datastar.NewSSE(w, httptest.NewRequest("GET", "/", nil)), f, []int64{id}); err != nil {
			t.Fatal(err)
		}
		return w.Body.String()
	}
	if out := push(store.Google, x.s.pushUpdated, 6); !strings.Contains(out, `getElementById("clip-6")`) {
		t.Errorf("a searched clip from Google should be redrawn in place: %s", out)
	}
	if out := push(store.Google, x.s.pushUpdated, 3); strings.Contains(out, "/clips/3/play") {
		t.Error("another clip joins those from Google")
	}
	seen(1, vision.Result{})
	if out := push(store.Everything, x.s.pushUpdated, 1); !strings.Contains(out, "selector #clip-1") || !strings.Contains(out, "mode remove") {
		t.Errorf("still there: %.400s", out)
	}
	if err := x.st.SetKept(ctx, 2, true); err != nil {
		t.Fatal(err)
	}
	shows("/", "23456")
	if out := push(store.Still, x.s.pushKept, 2); !strings.Contains(out, "mode remove") {
		t.Errorf("a kept clip isn't hidden: %.400s", out)
	}
}

func TestSchedulePage(t *testing.T) {
	x, ctx := newSite(t), context.Background()
	x.clip("old.mp4", 20)
	x.clip("week.mp4", 8)
	x.clip("new.mp4", 0)
	if code, body := x.do("GET", "/schedule", "", ""); code != 200 || !strings.Contains(body, "Not scheduled") || !strings.Contains(body, "1 clip, 10 B") {
		t.Fatal(code, body)
	}
	plan := func(kv ...string) url.Values {
		v := url.Values{"on": {"1"}, "days": {"7"}, "day": {"1", "4"}, "time": {"04:30"}}
		for i := 0; i < len(kv); i += 2 {
			v.Set(kv[i], kv[i+1])
		}
		return v
	}
	for _, bad := range [][]string{{"days", "0"}, {"days", "x"}, {"time", "25:00"}, {"day", "9"}, {"limit", "1", "max", ""}, {"limit", "1", "max", "-4"}, {"limit", "1", "max", "NaN"}} {
		if code, body := x.form("/schedule", plan(bad...)); code != 400 || !strings.Contains(body, "Not saved") {
			t.Errorf("%v: %d", bad, code)
		}
	}
	if v, _ := x.st.Setting(ctx, "cleanup"); v != "" {
		t.Fatal("something was saved:", v)
	}
	if code, _ := x.form("/schedule", plan()); code != 303 {
		t.Fatal("save", code)
	}
	p, err := x.s.plan(ctx)
	if err != nil || !p.On || p.Days != 7 || p.Minute != 270 || p.Weekdays != [7]bool{1: true, 4: true} || p.MaxBytes != 0 {
		t.Fatalf("%+v %v", p, err)
	}
	if !x.exists("old.mp4") {
		t.Fatal("saving must not delete")
	}
	if _, body := x.do("GET", "/schedule", "", ""); !strings.Contains(body, "2 clips, 20 B") || !strings.Contains(body, `value="04:30"`) {
		t.Error("the page doesn't show the plan")
	}
	if code, _ := x.form("/schedule/run", nil); code != 303 || x.exists("old.mp4") || x.exists("week.mp4") || !x.exists("new.mp4") {
		t.Error("clean up now", code)
	}
	if last, err := schedule.Last(ctx, x.st); err != nil || last.Deleted != 2 {
		t.Errorf("%+v %v", last, err)
	}

	// A limit that is already passed deletes at once, so it asks first.
	big, _ := x.st.Upsert(ctx, store.Clip{Path: filepath.Join(x.root, "big"), Device: "cam", Filename: "big", Size: 3 << 30, RecordedAt: time.Now(), ModTime: time.Now()})
	code, body := x.form("/schedule", plan("limit", "1", "max", "2"))
	if code != 409 || !strings.Contains(body, "straight away") || !strings.Contains(body, `name="sure" value="2147483648"`) {
		t.Error("no warning", big, code)
	}
	if code, _ := x.form("/schedule", plan("limit", "1", "max", "1", "sure", "2147483648")); code != 409 {
		t.Error("another limit has to be confirmed again", code)
	}
	if code, _ := x.form("/schedule", plan("limit", "1", "max", "2", "sure", "2147483648")); code != 303 {
		t.Error("confirmed", code)
	}
	if p, _ := x.s.plan(ctx); p.MaxBytes != 2<<30 {
		t.Errorf("%+v", p)
	}
}

func TestLayoutIsRemembered(t *testing.T) {
	x := newSite(t)
	for cookie, want := range map[string]string{"": "medium", "layout=list": "list", "layout=\"><script>": "medium"} {
		r := httptest.NewRequest("GET", "/", nil)
		r.Header.Set("Cookie", cookie)
		w := httptest.NewRecorder()
		x.h.ServeHTTP(w, r)
		if !strings.Contains(w.Body.String(), `data-layout="`+want+`"`) {
			t.Errorf("%q: not %s", cookie, want)
		}
	}
}

func TestTheme(t *testing.T) {
	x := newSite(t)
	for cookie, want := range map[string]string{"": "dark", "theme=dark": "dark", "theme=light": "light", "theme=x": "dark"} {
		for _, page := range []string{"/", "/schedule"} {
			r := httptest.NewRequest("GET", page, nil)
			r.Header.Set("Cookie", cookie)
			w := httptest.NewRecorder()
			x.h.ServeHTTP(w, r)
			if !strings.Contains(w.Body.String(), `data-theme="`+want+`"`) {
				t.Errorf("%s with %q isn't %s", page, cookie, want)
			}
		}
	}
}
