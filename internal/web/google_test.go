package web

import (
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"clipvault/internal/auth"
	"clipvault/internal/config"
	"clipvault/internal/events"
	"clipvault/internal/ghome"
	"clipvault/internal/health"
	"clipvault/internal/recorder"
	"clipvault/internal/store"
	"clipvault/internal/web/views"
)

type fakeGoogle struct {
	st    ghome.State
	asked int
}

func (f *fakeGoogle) State(context.Context) ghome.State { return f.st }
func (f *fakeGoogle) Fetch()                            { f.asked++ }
func (f *fakeGoogle) SetInterval(_ context.Context, n int) error {
	f.st.Every = n
	return nil
}

func TestFetchButton(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	s := New(config.Config{Auth: true, PageSize: 5}, st, events.NewBroker(), nil, auth.New(st),
		func() recorder.Status { return recorder.Status{} }, func() []health.Problem { return nil }, slog.New(slog.NewTextHandler(io.Discard, nil)))
	do := func(admin bool, post bool) (int, string) {
		w, h, r := httptest.NewRecorder(), s.home, httptest.NewRequest("GET", "/", nil)
		if post {
			h, r = s.admin(s.fetchNow), httptest.NewRequest("POST", "/google/fetch", nil)
		}
		h(w, r.WithContext(context.WithValue(context.Background(), userKey{}, store.User{Name: "x", Admin: admin})))
		return w.Code, w.Body.String()
	}
	if code, _ := do(true, true); code != 404 {
		t.Error("without Google", code)
	}
	f := &fakeGoogle{}
	s.Google = f
	if code, _ := do(true, true); code != 404 || f.asked != 0 {
		t.Error("without a sign-in at Google", code)
	}
	if _, body := do(true, false); strings.Contains(body, "/google/fetch") {
		t.Error("a button that can't work")
	}
	f.st = ghome.State{On: true, Result: "Failed <b>"}
	if _, body := do(true, false); !strings.Contains(body, "Fetch from Google") || !strings.Contains(body, "Failed &lt;b&gt;") {
		t.Error("no button or result")
	}
	if _, body := do(false, false); strings.Contains(body, "/google/fetch") || strings.Contains(body, "Failed") {
		t.Error("shown to someone who is no admin")
	}
	if code, _ := do(false, true); code != 403 || f.asked != 0 {
		t.Error("someone who is no admin fetched", code)
	}
	if code, _ := do(true, true); code != 204 || f.asked != 1 {
		t.Error("fetching", code, f.asked)
	}
	f.st.Busy = true
	if _, body := do(true, false); !strings.Contains(body, "Fetching…") {
		t.Error("not shown as busy")
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest("POST", "/google/fetch", nil))
	if w.Code != 401 || f.asked != 1 {
		t.Error("fetched without signing in", w.Code)
	}
}

func TestInterval(t *testing.T) {
	x, f := newSite(t), &fakeGoogle{}
	const form = "application/x-www-form-urlencoded"
	x.s.Google = f
	if _, body := x.do("GET", "/schedule", "", ""); strings.Contains(body, "/google/every") {
		t.Error("shown without a sign-in at Google")
	}
	if code, _ := x.do("POST", "/google/every", form, "every=5"); code != 404 {
		t.Error("changed without a sign-in at Google", code)
	}
	f.st = ghome.State{On: true, Every: 2}
	for _, bad := range []string{"", "every=0", "every=-5", "every=7", "every=x"} {
		if code, _ := x.do("POST", "/google/every", form, bad); code != 400 || f.st.Every != 2 {
			t.Errorf("%q: %d", bad, code)
		}
	}
	if code, _ := x.do("POST", "/google/every", form, "every=15"); code != 303 || f.st.Every != 15 {
		t.Error("not changed", code)
	}
	if _, body := x.do("GET", "/schedule?done=google", "", ""); !strings.Contains(body, `<option value="15" selected>15 minutes</option>`) || !strings.Contains(body, "checks Google this often") {
		t.Error("not shown")
	}
}

func TestFetchProgress(t *testing.T) {
	show := func(st ghome.State, admin bool) string {
		var b strings.Builder
		if err := views.FetchProgress(st, admin).Render(t.Context(), &b); err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
	half := ghome.Progress{Camera: "Front <door>", Step: 2, Of: 4, Download: true, Got: 1 << 20, Size: 2 << 20}
	for _, c := range []struct {
		st   ghome.State
		want []string
	}{
		{ghome.State{On: true, Busy: true}, []string{"Asking Google", "progress-unknown"}},
		{ghome.State{On: true, Busy: true, Progress: ghome.Progress{Camera: "Yard", Step: 1, Of: 3}}, []string{"Checking Yard (1 of 3)", "progress-unknown"}},
		{ghome.State{On: true, Progress: half}, []string{"Clip 2 of 4 · Front &lt;door&gt;", "1.0 MB of 2.0 MB", `aria-valuenow="37"`, "width: 37.5%"}},
	} {
		got := show(c.st, true)
		for _, w := range c.want {
			if !strings.Contains(got, w) {
				t.Errorf("%q is missing in %s", w, got)
			}
		}
		if got := show(c.st, false); strings.Contains(got, "progressbar") {
			t.Error("shown to someone who is no admin")
		}
	}
	for _, st := range []ghome.State{{}, {On: true}, {On: true, Progress: ghome.Progress{Camera: "Yard", Step: 1, Of: 3}}} {
		if got := show(st, true); strings.Contains(got, "progressbar") {
			t.Errorf("a bar for %+v", st)
		}
	}
}
