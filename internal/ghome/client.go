// Package ghome downloads the clips Google itself recorded. Google has no public interface for
// that, so this talks to the one its Google Home app uses. It can stop working at any time, and
// needs a key to the whole Google account (a "master token"): use an account made for this.
package ghome

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

const (
	app       = "com.google.android.apps.chromecast.app" // Google Home, with its public signature
	appSig    = "24bb24c05e47e0aefa68a58a766179d9b613a600"
	loginSig  = "38918a453d07199354f8b19af05ec6562ced5788" // Google Play Services
	homeScope = "oauth2:https://www.google.com/accounts/OAuthLogin"
	nestScope = "oauth2:https://www.googleapis.com/auth/nest-account"
	maxClip   = 1 << 30
)

// ErrSignIn means that Google no longer accepts the saved key.
var ErrSignIn = errors.New("Google doesn't accept the saved sign-in: run `clipvault google` again")

// Account is the saved sign-in. Token opens the whole Google account: never log it.
type Account struct {
	Email   string `json:"email"`
	Token   string `json:"token"`
	Android string `json:"android"` // a made-up device number, which has to stay the same
}

// Camera is one that Google keeps recordings of.
type Camera struct{ ID, Name string }

// Event is a stretch of video at Google.
type Event struct {
	Start  time.Time
	Length time.Duration
}

func (e Event) End() time.Time { return e.Start.Add(e.Length) }

type Client struct {
	Account Account

	// Endpoints, replaced in tests.
	AuthURL, HomeURL, TraitsURL, VideoURL string

	auth, http *http.Client
	mu         sync.Mutex
	tokens     map[string]access
}

type access struct {
	token string
	until time.Time
}

func New(a Account) *Client {
	return &Client{
		Account:   a,
		AuthURL:   "https://android.clients.google.com/auth",
		HomeURL:   "https://googlehomefoyer-pa.googleapis.com",
		TraitsURL: "https://googlehomefoyer-pa.clients6.google.com",
		VideoURL:  "https://nest-camera-frontend.googleapis.com",
		// Google turns sign-ins away that offer HTTP/2 or no session tickets. Setting a TLS
		// configuration without asking for HTTP/2 leaves it out, and the cache turns tickets on.
		auth: &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{
			Proxy: http.ProxyFromEnvironment, TLSClientConfig: &tls.Config{ClientSessionCache: tls.NewLRUClientSessionCache(4)},
		}},
		http:   &http.Client{}, // which doesn't pass the key on when sent to another site
		tokens: map[string]access{},
	}
}

// SignIn turns the short-lived oauth_token cookie of Google's sign-in page into a key that lasts.
func (c *Client) SignIn(ctx context.Context, email, cookie string) error {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return err
	}
	a := Account{Email: strings.TrimSpace(email), Android: hex.EncodeToString(b)}
	r, err := c.login(ctx, url.Values{
		"Email": {a.Email}, "Token": {strings.TrimSpace(cookie)}, "ACCESS_TOKEN": {"1"}, "add_account": {"1"},
		"service": {"ac2dm"}, "androidId": {a.Android}, "client_sig": {loginSig}, "callerSig": {loginSig},
		"droidguard_results": {"dummy123"},
	})
	if err != nil {
		return err
	}
	if a.Token = r["Token"]; a.Token == "" {
		return fmt.Errorf("Google refused the sign-in (%s): sign in again and copy a fresh oauth_token", reason(r))
	}
	c.mu.Lock()
	c.Account, c.tokens = a, map[string]access{}
	c.mu.Unlock()
	return nil
}

func reason(r map[string]string) string {
	if r["Error"] == "" {
		return "no reason given"
	}
	return r["Error"]
}

// login posts to Google's sign-in for Android and reads its lines of key=value.
func (c *Client) login(ctx context.Context, form url.Values) (map[string]string, error) {
	for k, v := range map[string]string{
		"accountType": "HOSTED_OR_GOOGLE", "has_permission": "1", "source": "android", "device_country": "us",
		"operatorCountry": "us", "lang": "en", "sdk_version": "17", "google_play_services_version": "240913000",
	} {
		form.Set(k, v)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.AuthURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", "GoogleAuth/1.4")
	req.Header.Set("Accept-Encoding", "identity")
	res, err := c.auth.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for line := range strings.Lines(string(b)) {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			out[k] = v
		}
	}
	if res.StatusCode >= 500 || res.StatusCode == http.StatusTooManyRequests {
		return nil, fmt.Errorf("Google's sign-in answered %d", res.StatusCode)
	}
	return out, nil
}

// access returns a key for one part of Google, good for an hour.
func (c *Client) access(ctx context.Context, scope string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if t := c.tokens[scope]; time.Now().Before(t.until) {
		return t.token, nil
	}
	r, err := c.login(ctx, url.Values{
		"Email": {c.Account.Email}, "EncryptedPasswd": {c.Account.Token}, "service": {scope},
		"androidId": {c.Account.Android}, "app": {app}, "client_sig": {appSig},
	})
	if err != nil {
		return "", err
	}
	if r["Auth"] == "" {
		return "", fmt.Errorf("%w (%s)", ErrSignIn, reason(r))
	}
	c.tokens[scope] = access{r["Auth"], time.Now().Add(50 * time.Minute)}
	return r["Auth"], nil
}

// send adds the key for scope and returns the answer if it is a good one.
func (c *Client) send(req *http.Request, scope string) (*http.Response, error) {
	token, err := c.access(req.Context(), scope)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(res.Body, 4<<10))
		res.Body.Close()
		if res.StatusCode == http.StatusUnauthorized { // ask for a new one next time
			c.mu.Lock()
			delete(c.tokens, scope)
			c.mu.Unlock()
		}
		return nil, &refusal{res.StatusCode, whyNot(b)}
	}
	return res, nil
}

// refusal is an answer other than yes, with what Google said about it.
type refusal struct {
	code int
	why  string
}

func (r *refusal) Error() string {
	s := fmt.Sprintf("Google answered %d", r.code)
	if r.why != "" {
		s += " (" + r.why + ")"
	}
	return s
}

var tagRe = regexp.MustCompile(`(?s)<(style|script|title).*?</(style|script|title)>|<[^>]*>`)

// whyNot finds the words in the body of a refusal, which may be JSON, a web page or plain text.
func whyNot(b []byte) string {
	var j struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	s := string(b)
	if json.Unmarshal(b, &j) == nil && j.Error.Message != "" {
		s = j.Error.Message
	}
	s = strings.Join(strings.FieldsFunc(tagRe.ReplaceAllString(s, " "), func(r rune) bool { return unicode.IsSpace(r) || !unicode.IsPrint(r) }), " ")
	if r := []rune(s); len(r) > 200 {
		s = string(r[:200]) + "…"
	}
	return s
}

// Cameras lists the Nest cameras of the account's home.
func (c *Client) Cameras(ctx context.Context) ([]Camera, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	// One gRPC call by hand: a flag and a length, then the message, which is empty.
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.HomeURL+"/google.internal.home.foyer.v1.StructuresService/GetHomeGraph", bytes.NewReader(make([]byte, 5)))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/grpc")
	req.Header.Set("TE", "trailers")
	res, err := c.send(req, homeScope)
	if err != nil {
		return nil, fmt.Errorf("list of cameras: %w", err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, 32<<20))
	if err != nil {
		return nil, fmt.Errorf("list of cameras: %w", err)
	}
	status := res.Trailer.Get("Grpc-Status") + res.Header.Get("Grpc-Status")
	if status != "" && status != "0" {
		return nil, fmt.Errorf("list of cameras: Google answered with error %s", status)
	}
	if len(b) < 5 || b[0] != 0 || int(binary.BigEndian.Uint32(b[1:5])) > len(b)-5 {
		return nil, errors.New("list of cameras: Google's answer has changed")
	}
	msg := b[5 : 5+int(binary.BigEndian.Uint32(b[1:5]))]

	var out []Camera
	for _, home := range fields(msg, 2) {
		for _, d := range fields(home, 7) {
			traits := bytes.Join(fields(d, 7), []byte(" "))
			if !bytes.Contains(traits, []byte("CameraStream")) || !strings.Contains(text(d, 17, 2), "Nest") {
				continue
			}
			cam := Camera{ID: text(d, 1, 2, 2), Name: text(d, 4)}
			if !strings.HasPrefix(cam.ID, "DEVICE_") { // an older camera that moved to Google Home
				if cam.ID, err = c.moved(ctx, text(d, 1, 1)); err != nil {
					return nil, fmt.Errorf("%s: %w", cam.Name, err)
				}
			}
			if cam.ID != "" && cam.Name != "" {
				out = append(out, cam)
			}
		}
	}
	return out, nil
}

var movedRe = regexp.MustCompile(`/dashmanifest/[^"\\]*?/device/(DEVICE_[A-Za-z0-9_-]+)`)

// moved finds the number an older camera has now, or "" if it has none.
func (c *Client) moved(ctx context.Context, id string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.TraitsURL+"/$rpc/google.internal.home.foyer.v1.HomeControlService/GetTraits", strings.NewReader("[[["+strconv.Quote(id)+"]]]"))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json+protobuf")
	res, err := c.send(req, homeScope)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if m := movedRe.FindSubmatch(b); m != nil {
		return string(m[1]), nil
	}
	return "", err
}

var deviceRe = regexp.MustCompile(`^DEVICE_[A-Za-z0-9_-]+$`)

func (c *Client) video(ctx context.Context, kind, device string, q url.Values) (*http.Response, error) {
	if !deviceRe.MatchString(device) {
		return nil, errors.New("this is not a camera's number")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.VideoURL+"/"+kind+"/namespace/nest-phoenix-prod/device/"+device+"?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	return c.send(req, nestScope)
}

// Events lists what a camera recorded between two times.
func (c *Client) Events(ctx context.Context, device string, from, to time.Time) ([]Event, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	const stamp = "2006-01-02T15:04:05.000Z"
	res, err := c.video(ctx, "dashmanifest", device, url.Values{
		"start_time": {from.UTC().Format(stamp)}, "end_time": {to.UTC().Format(stamp)}, "types": {"4"}, "variant": {"2"},
	})
	if err != nil {
		return nil, fmt.Errorf("list of clips: %w", err)
	}
	defer res.Body.Close()
	var m struct {
		XMLName xml.Name `xml:"MPD"`
		Periods []struct {
			At     string `xml:"programDateTime,attr"`
			Length string `xml:"duration,attr"`
		} `xml:"Period"`
	}
	if err := xml.NewDecoder(io.LimitReader(res.Body, 64<<20)).Decode(&m); err != nil {
		return nil, fmt.Errorf("list of clips: Google's answer has changed: %w", err)
	}
	var out []Event
	for _, p := range m.Periods {
		at, err := time.Parse(time.RFC3339, p.At)
		length, ok := isoDuration(p.Length)
		if err != nil || !ok {
			return nil, errors.New("list of clips: Google's answer has changed")
		}
		if length > 0 {
			out = append(out, Event{at, length})
		}
	}
	return out, nil
}

// counter tells how many bytes have passed.
type counter struct {
	n    int64
	tell func(n int64)
}

func (c *counter) Write(p []byte) (int, error) {
	c.n += int64(len(p))
	c.tell(c.n)
	return len(p), nil
}

// Download writes a clip to w. It tells got how many bytes there are so far, and in all if Google
// says so, or else 0.
func (c *Client) Download(ctx context.Context, device string, e Event, w io.Writer, got func(n, size int64)) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	res, err := c.video(ctx, "mp4clip", device, url.Values{
		"start_time": {strconv.FormatInt(e.Start.UnixMilli(), 10)}, "end_time": {strconv.FormatInt(e.End().UnixMilli(), 10)},
	})
	if err != nil {
		return err
	}
	defer res.Body.Close()
	head := make([]byte, 12)
	if _, err := io.ReadFull(res.Body, head); err != nil || string(head[4:8]) != "ftyp" {
		return errors.New("Google sent something that isn't a video")
	}
	if _, err := w.Write(head); err != nil {
		return err
	}
	size := max(res.ContentLength, 0)
	count := &counter{n: int64(len(head)), tell: func(n int64) { got(n, size) }}
	n, err := io.Copy(io.MultiWriter(w, count), io.LimitReader(res.Body, maxClip))
	if err == nil && n == maxClip {
		err = errors.New("the clip is too large")
	}
	return err
}

var isoRe = regexp.MustCompile(`^P(?:(\d+)D)?(?:T(?:(\d+)H)?(?:(\d+)M)?(?:(\d+(?:\.\d+)?)S)?)?$`)

// isoDuration reads lengths like PT1M30.5S.
func isoDuration(s string) (time.Duration, bool) {
	m := isoRe.FindStringSubmatch(s)
	if m == nil {
		return 0, false
	}
	var sec float64
	for i, unit := range []float64{86400, 3600, 60, 1} {
		n, _ := strconv.ParseFloat("0"+m[i+1], 64)
		sec += n * unit
	}
	return time.Duration(sec * float64(time.Second)), true
}

// fields returns every field number n of a protobuf message that holds text or a message.
func fields(b []byte, n uint64) (out [][]byte) {
	for len(b) > 0 {
		tag, k := binary.Uvarint(b)
		if k <= 0 {
			return out
		}
		b = b[k:]
		size := uint64(0)
		switch tag & 7 {
		case 0:
			_, k := binary.Uvarint(b)
			if k <= 0 {
				return out
			}
			size = uint64(k)
		case 1:
			size = 8
		case 5:
			size = 4
		case 2:
			l, k := binary.Uvarint(b)
			if k <= 0 || l > uint64(len(b)-k) {
				return out
			}
			b = b[k:]
			if tag>>3 == n {
				out = append(out, b[:l])
			}
			size = l
		default:
			return out
		}
		if size > uint64(len(b)) {
			return out
		}
		b = b[size:]
	}
	return out
}

// text follows a path of field numbers to a piece of text.
func text(b []byte, path ...uint64) string {
	for _, n := range path {
		f := fields(b, n)
		if len(f) == 0 {
			return ""
		}
		b = f[0]
	}
	return string(b)
}
