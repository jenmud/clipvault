package ghome

import (
	"context"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func field(n uint64, b string) string {
	return string(binary.AppendUvarint(binary.AppendUvarint(nil, n<<3|2), uint64(len(b)))) + b
}

func device(home, id, name, model, trait string) string {
	return field(7, field(1, field(1, home)+field(2, field(1, "p")+field(2, id)))+field(4, name)+field(7, "action.devices.traits.OnOff")+field(7, trait)+field(17, field(2, model)))
}

type fake struct {
	t                *testing.T
	events           []Event
	broken           map[int64]bool // clips that can't be fetched
	denied           bool
	downloads, homes int
	keeps            time.Duration // how far back the plan goes; 0 is forever
	lists            int
}

const camera = "action.devices.traits.CameraStream"

func (f *fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/auth":
		if r.TLS.NegotiatedProtocol != "" || r.ProtoMajor != 1 {
			f.t.Error("the sign-in offered HTTP/2, which Google refuses")
		}
		switch {
		case f.denied:
			w.WriteHeader(403)
			fmt.Fprint(w, "Error=BadAuthentication\n")
		case r.FormValue("Token") == "oauth2_4/cookie" && r.FormValue("service") == "ac2dm" && len(r.FormValue("androidId")) == 16:
			fmt.Fprint(w, "Token=aas_et/key=\nEmail=x\n")
		case r.FormValue("EncryptedPasswd") == "aas_et/key=" && strings.HasPrefix(r.FormValue("service"), "oauth2:"):
			fmt.Fprint(w, "Auth=for "+r.FormValue("service")+"\n")
		default:
			fmt.Fprint(w, "Error=BadAuthentication\n")
		}
	case strings.HasSuffix(r.URL.Path, "/GetHomeGraph"):
		f.homes++
		if r.Header.Get("Authorization") != "Bearer for "+homeScope || r.ProtoMajor != 2 {
			f.t.Error("bad call for the list of cameras:", r.Proto, r.Header)
		}
		w.Header().Set("Content-Type", "application/grpc")
		w.Header().Set("Trailer", "Grpc-Status")
		msg := "\x08\x05" + field(2, field(1, "home")+
			device("a", "DEVICE_one", "Front door", "Nest Cam", camera)+device("b", "old", "Kitchen", "Nest Cam IQ", camera)+
			device("c", "lamp", "Lamp", "Bulb", "x")+device("d", "DEVICE_tv", "Other camera", "Acme", camera))
		w.Write(append(binary.BigEndian.AppendUint32([]byte{0}, uint32(len(msg))), msg...))
		w.Header().Set("Grpc-Status", "0")
	case strings.HasSuffix(r.URL.Path, "/GetTraits"):
		if b, _ := io.ReadAll(r.Body); string(b) != `[[["b"]]]` {
			f.t.Errorf("asked for %s", b)
		}
		fmt.Fprint(w, `[["x",["https://nest-camera-frontend.googleapis.com/dashmanifest/namespace/nest-phoenix-prod/device/DEVICE_two?x"]]]`)
	case strings.HasPrefix(r.URL.Path, "/dashmanifest/"):
		if r.Header.Get("Authorization") != "Bearer for "+nestScope {
			f.t.Error("wrong key for video")
		}
		from, err := time.Parse(time.RFC3339, r.FormValue("start_time"))
		if err != nil {
			f.t.Error(err)
		}
		if to, err := time.Parse(time.RFC3339, r.FormValue("end_time")); err != nil || to.Sub(from) > 24*time.Hour {
			w.WriteHeader(400) // as Google does
			return
		}
		if f.lists++; f.keeps > 0 && time.Since(from) > f.keeps {
			w.WriteHeader(400)
			fmt.Fprint(w, `{"error": {"code": 400, "message": "too\n long ago"}}`)
			return
		}
		fmt.Fprint(w, `<?xml version="1.0"?><MPD xmlns="urn:mpeg:dash:schema:mpd:2011">`)
		for _, e := range f.events {
			if strings.HasSuffix(r.URL.Path, "DEVICE_one") && !e.Start.Before(from) {
				fmt.Fprintf(w, `<Period programDateTime="%s" duration="PT%.3fS"><AdaptationSet/></Period>`, e.Start.UTC().Format("2006-01-02T15:04:05.000Z"), e.Length.Seconds())
			}
		}
		fmt.Fprint(w, `</MPD>`)
	case strings.HasPrefix(r.URL.Path, "/mp4clip/"):
		f.downloads++
		at, _ := strconv.ParseInt(r.FormValue("start_time"), 10, 64)
		if f.broken[at] {
			http.Error(w, "no", 404)
			return
		}
		fmt.Fprintf(w, "\x00\x00\x00\x18ftypisom%d-%s", at, r.FormValue("end_time"))
	default:
		http.NotFound(w, r)
	}
}

func start(t *testing.T) (*fake, func(Account) *Client) {
	f := &fake{t: t, broken: map[int64]bool{}}
	srv := httptest.NewUnstartedServer(f)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return f, func(a Account) *Client {
		c := New(a)
		c.AuthURL, c.HomeURL, c.TraitsURL, c.VideoURL = srv.URL+"/auth", srv.URL, srv.URL, srv.URL
		roots := x509.NewCertPool()
		roots.AddCert(srv.Certificate())
		c.auth.Transport.(*http.Transport).TLSClientConfig.RootCAs = roots
		c.http = srv.Client()
		return c
	}
}

type memory map[string]string

func (m memory) Setting(_ context.Context, k string) (string, error) { return m[k], nil }
func (m memory) SetSetting(_ context.Context, k, v string) error     { m[k] = v; return nil }

func TestSignIn(t *testing.T) {
	_, connect := start(t)
	c := connect(Account{})
	if err := c.SignIn(t.Context(), "x@example.com", "wrong"); err == nil || !strings.Contains(err.Error(), "BadAuthentication") {
		t.Fatal(err)
	}
	if err := c.SignIn(t.Context(), " x@example.com\n", "oauth2_4/cookie\n"); err != nil {
		t.Fatal(err)
	}
	if c.Account.Email != "x@example.com" || c.Account.Token != "aas_et/key=" {
		t.Fatalf("%+v", c.Account)
	}
	cams, err := c.Cameras(t.Context())
	if want := "[{DEVICE_one Front door} {DEVICE_two Kitchen}]"; err != nil || fmt.Sprint(cams) != want {
		t.Fatal(cams, err)
	}
}

func TestSync(t *testing.T) {
	f, connect := start(t)
	ctx, m, root := t.Context(), memory{}, t.TempDir()
	saved := 0
	s := &Sync{Settings: m, Root: root, Folder: strings.ToLower, New: connect, Log: slog.New(slog.DiscardHandler), Saved: func() { saved++ }}
	once := func(files int) {
		t.Helper()
		if err := s.Once(ctx); err != nil {
			t.Fatal(err)
		}
		if got, _ := filepath.Glob(root + "/*/*"); len(got) != files {
			t.Fatalf("%d files, want %d: %q", len(got), files, got)
		}
	}
	once(0)
	if f.homes != 0 {
		t.Fatal("asked Google without a sign-in")
	}
	if err := Save(ctx, m, Account{"x@example.com", "aas_et/key=", "0123456789abcdef"}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Truncate(time.Millisecond)
	a, b := Event{now.Add(-3 * time.Hour), 30500 * time.Millisecond}, Event{now.Add(-2 * time.Hour), 30 * time.Minute}
	f.events = []Event{{now.Add(-48 * time.Hour), time.Minute}, a, b, {now.Add(-40 * time.Second), 10 * time.Second}}
	once(2) // not the one from two days ago, nor the one that may go on
	path := filepath.Join(root, "front door", a.Start.Format("20060102-150405")+"_google.mp4")
	if got, err := os.ReadFile(path); err != nil || !strings.HasSuffix(string(got), fmt.Sprintf("ftypisom%d-%d", a.Start.UnixMilli(), a.End().UnixMilli())) {
		t.Fatalf("%q %v", got, err)
	}
	if got, _ := os.ReadFile(filepath.Join(root, "front door", b.Start.Format("20060102-150405")+"_google.mp4")); !strings.HasSuffix(string(got), fmt.Sprint(b.Start.Add(longest).UnixMilli())) {
		t.Errorf("the long clip isn't cut: %q", got)
	}
	if saved != 1 {
		t.Error("nobody was told")
	}

	os.Remove(path) // deleted by the user, so it stays away, also after a restart
	s = &Sync{Settings: m, Root: root, Folder: strings.ToLower, New: connect, Log: s.Log}
	once(1)
	if f.downloads != 2 {
		t.Error("fetched again:", f.downloads)
	}

	// One clip that fails doesn't stop the others, and is given up in the end.
	bad, good := Event{now.Add(-time.Hour), time.Minute}, Event{now.Add(-30 * time.Minute), time.Minute}
	f.broken[bad.Start.UnixMilli()] = true
	f.events = append(f.events, bad, good)
	for range attempts - 1 {
		if err := s.Once(ctx); err == nil || !strings.Contains(err.Error(), "404") {
			t.Fatal(err)
		}
	}
	once(2)
	n := f.downloads
	once(2)
	if f.downloads != n {
		t.Error("still trying")
	}

	f.denied = true
	s.client = nil
	if err := s.Once(ctx); !errors.Is(err, ErrSignIn) || strings.Contains(err.Error(), "aas_et") {
		t.Fatal(err)
	}
	if err := Save(ctx, m, Account{}); err != nil || strings.Contains(m[accountKey], "aas_et") {
		t.Fatal("the key is still there", err)
	}
	once(2)
}

// Google lists a day at most, and every fetch but the first looks back further than that.
func TestMoreThanADay(t *testing.T) {
	f, connect := start(t)
	m, root := memory{}, t.TempDir()
	Save(t.Context(), m, Account{"x@example.com", "aas_et/key=", "0123456789abcdef"})
	s := &Sync{Settings: m, Root: root, Folder: strings.ToLower, New: connect, Log: slog.New(slog.DiscardHandler)}
	now := time.Now().Truncate(time.Millisecond)
	f.events = []Event{{now.Add(-50 * time.Hour), time.Minute}, {now.Add(-30 * time.Hour), time.Minute}, {now.Add(-time.Hour), time.Minute}}
	s.remember(t.Context(), done{Checked: now.Add(-10 * time.Hour)}) // so from 34 hours ago
	for range 2 {
		if err := s.Once(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got, _ := filepath.Glob(root + "/*/*"); len(got) != 2 {
			t.Fatalf("got %q", got)
		}
	}
}

// Google refuses to list clips from before the plan's history.
func TestShortHistory(t *testing.T) {
	f, connect := start(t)
	m, root := memory{}, t.TempDir()
	Save(t.Context(), m, Account{"x@example.com", "aas_et/key=", "0123456789abcdef"})
	s := &Sync{Settings: m, Root: root, Folder: strings.ToLower, New: connect, Log: slog.New(slog.DiscardHandler)}
	now := time.Now().Truncate(time.Millisecond)
	for _, h := range []int{1, 2, 4, 5, 20} {
		f.events = append(f.events, Event{now.Add(-time.Duration(h) * time.Hour), time.Minute})
	}
	f.keeps = 6*time.Hour + time.Minute
	if err := s.Once(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got, _ := filepath.Glob(root + "/*/*"); len(got) != 4 {
		t.Fatalf("got %q", got)
	}
	f.lists = 0
	if err := s.Once(t.Context()); err != nil || f.lists != 2 {
		t.Errorf("asked %d times for two cameras, %v", f.lists, err)
	}
	f.keeps = time.Minute // refused whatever the period
	if err := s.Once(t.Context()); err == nil || !strings.Contains(err.Error(), "400 (too long ago)") {
		t.Error(err)
	}
}

func TestWhyNot(t *testing.T) {
	for in, want := range map[string]string{
		"": "", "plain\n text": "plain text",
		"<html><title>Error</title><style>a{}</style><p>Bad <b>request</b></p>": "Bad request",
	} {
		if got := whyNot([]byte(in)); got != want {
			t.Errorf("%q: %q", in, got)
		}
	}
}

func TestDriveAway(t *testing.T) {
	f, connect := start(t)
	m := memory{}
	Save(t.Context(), m, Account{"x@example.com", "aas_et/key=", "0123456789abcdef"})
	s := &Sync{Settings: m, Root: "/nowhere", Folder: strings.ToLower, New: connect, Check: func() error { return errors.New("away") }}
	if err := s.Once(t.Context()); err != nil || f.homes != 0 {
		t.Fatal(err, f.homes)
	}
}

func TestIsoDuration(t *testing.T) {
	for s, want := range map[string]time.Duration{"PT1M30.5S": 90500 * time.Millisecond, "PT2H": 2 * time.Hour, "P1DT1S": 24*time.Hour + time.Second, "PT0S": 0} {
		if got, ok := isoDuration(s); !ok || got != want {
			t.Error(s, got, ok)
		}
	}
	if _, ok := isoDuration("90"); ok {
		t.Error("90 is not a length")
	}
}

// Whatever Google sends must not crash ClipVault.
func FuzzFields(f *testing.F) {
	f.Add([]byte(device("a", "b", "c", "d", "e")))
	f.Fuzz(func(t *testing.T, b []byte) { text(b, 7, 1, 2); fields(b, 4) })
}

// safe is a memory that several may use at once.
type safe struct {
	sync.Mutex
	m memory
}

func (s *safe) Setting(ctx context.Context, k string) (string, error) {
	s.Lock()
	defer s.Unlock()
	return s.m.Setting(ctx, k)
}

func (s *safe) SetSetting(ctx context.Context, k, v string) error {
	s.Lock()
	defer s.Unlock()
	return s.m.SetSetting(ctx, k, v)
}

// Asking for a round doesn't wait for the next one, and says what came of it.
func TestFetchNow(t *testing.T) {
	f, connect := start(t)
	m, root := &safe{m: memory{}}, t.TempDir()
	changes, away := make(chan struct{}, 100), false
	s := &Sync{Settings: m, Root: root, Folder: strings.ToLower, New: connect, Log: slog.New(slog.DiscardHandler),
		Changed: func() { changes <- struct{}{} }, Check: func() error {
			if away {
				return errors.New("no drive")
			}
			return nil
		}}
	if s.State(t.Context()).On {
		t.Error("on without a sign-in")
	}
	Save(t.Context(), m, Account{"x@example.com", "aas_et/key=", "0123456789abcdef"})
	now := time.Now().Truncate(time.Millisecond)
	bad := now.Add(-2 * time.Hour)
	f.events = []Event{{now.Add(-time.Hour), time.Minute}, {bad, time.Minute}, {now.Add(-30 * time.Second), 20 * time.Second}}
	expect := func(want string, failed bool) {
		t.Helper()
		for end := time.Now().Add(5 * time.Second); s.State(t.Context()).Busy; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal("nothing happened")
			}
		}
		if st := s.State(t.Context()); !strings.Contains(st.Result, want) || st.Bad != failed {
			t.Errorf("%+v, want %q", st, want)
		}
	}
	ask := func(want string, failed bool) { t.Helper(); s.Fetch(); expect(want, failed) }
	ctx, cancel := context.WithCancel(t.Context())
	over := make(chan struct{})
	s.Fetch()
	s.Fetch() // twice is once
	if st := s.State(t.Context()); !st.On || !st.Busy {
		t.Errorf("after asking: %+v", st)
	}
	go func() { s.Run(ctx); close(over) }()
	expect("Fetched 2 new clips", false) // and not the one that ended just now
	time.Sleep(50 * time.Millisecond)
	expect("Fetched 2 new clips", false) // no other round has followed
	ask("no new clips", false)
	if got, _ := filepath.Glob(root + "/*/*"); len(got) != 2 {
		t.Errorf("got %q", got)
	}
	f.events = append(f.events, Event{now.Add(-3 * time.Hour), time.Minute})
	ask("Fetched 1 new clip", false)
	late := now.Add(-4 * time.Hour)
	f.events, f.broken[late.UnixMilli()] = append(f.events, Event{late, time.Minute}), true
	for range attempts + 2 {
		ask("Google answered 404", true) // and it isn't given up
	}
	delete(f.broken, late.UnixMilli())
	ask("Fetched 1 new clip", false)
	away = true
	ask("can't be reached", true)
	if s.Problem() != "" {
		t.Error("the missing drive was reported twice")
	}
	if n := s.State(t.Context()).Every; n != 2 {
		t.Error("looks every", n)
	}
	if s.SetInterval(t.Context(), 0) == nil || s.SetInterval(t.Context(), 7) == nil {
		t.Error("took an interval that isn't offered")
	}
	away = false
	f.events = append(f.events, Event{now.Add(-5 * time.Hour), time.Minute})
	if err := s.SetInterval(t.Context(), 15); err != nil || s.State(t.Context()).Every != 15 {
		t.Error("not changed:", err)
	}
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) { // it starts with a look
		if got, _ := filepath.Glob(root + "/*/*.mp4"); len(got) == 5 {
			break
		} else if time.Now().After(end) {
			t.Fatalf("got %q", got)
		}
	}
	if len(changes) < 10 {
		t.Error("the page wasn't told")
	}
	cancel()
	<-over
}

// The page hears which camera is being checked and how far the downloads are.
func TestProgress(t *testing.T) {
	f, connect := start(t)
	now := time.Now().Truncate(time.Millisecond)
	f.events = []Event{{now.Add(-time.Hour), time.Minute}, {now.Add(-2 * time.Hour), time.Minute}}
	m := &safe{m: memory{}}
	Save(t.Context(), m, Account{"x@example.com", "aas_et/key=", "0123456789abcdef"})
	s := &Sync{Settings: m, Root: t.TempDir(), Folder: strings.ToLower, New: connect, Log: slog.New(slog.DiscardHandler)}
	var steps []string
	s.Moved = func() {
		p := s.State(t.Context()).Progress
		if sh := p.Share(); p.Got > 0 && (sh < 0 || sh > 1) || !p.Download && sh != -1 {
			t.Errorf("%+v is %f done", p, sh)
		}
		steps = append(steps, fmt.Sprint(p.Camera, " ", p.Step, "/", p.Of, " ", p.Download))
	}
	finish := make(chan struct{}, 1)
	s.Changed = func() {
		if !s.State(t.Context()).Busy {
			finish <- struct{}{}
		}
	}
	round := func(want ...string) {
		t.Helper()
		steps = nil
		ctx, cancel := context.WithCancel(t.Context())
		over := make(chan struct{})
		go func() { s.Run(ctx); close(over) }()
		select {
		case <-finish:
		case <-time.After(time.Second): // nothing to tell
		}
		cancel()
		<-over
		if strings.Join(steps, ", ") != strings.Join(want, ", ") {
			t.Errorf("got %q, want %q", steps, want)
		}
		if p := s.State(t.Context()).Progress; p != (Progress{}) {
			t.Errorf("left over: %+v", p)
		}
	}
	s.Fetch()
	round("Front door 1/2 false", "Kitchen 2/2 false", "Front door 1/2 true", "Front door 2/2 true")
	round() // by itself, with nothing new
	f.events = append(f.events, Event{now.Add(-3 * time.Hour), time.Minute})
	round("Front door 1/1 true") // by itself, with a clip

	for _, c := range []struct {
		p    Progress
		want float64
	}{
		{Progress{}, -1},
		{Progress{Step: 1, Of: 3}, -1},
		{Progress{Step: 1, Of: 1, Download: true, Got: 5}, -1},
		{Progress{Step: 1, Of: 1, Download: true, Got: 5, Size: 10}, 0.5},
		{Progress{Step: 3, Of: 4, Download: true, Got: 5}, 0.5},
		{Progress{Step: 4, Of: 4, Download: true, Got: 30, Size: 10}, 1},
	} {
		if got := c.p.Share(); got != c.want {
			t.Errorf("%+v: %f, want %f", c.p, got, c.want)
		}
	}
}
