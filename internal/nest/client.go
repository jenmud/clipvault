// Package nest talks to Google's Smart Device Management (SDM) API: it lists cameras,
// receives their events through Cloud Pub/Sub and opens live streams.
package nest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	// RedirectURI is where Google sends the browser after sign-in. It must be listed on the
	// OAuth client. The page itself is irrelevant: only the code in its address is used.
	RedirectURI = "https://www.google.com"
	scopes      = "https://www.googleapis.com/auth/sdm.service https://www.googleapis.com/auth/pubsub"
)

// ErrSignIn means Google no longer accepts the saved sign-in.
var ErrSignIn = errors.New("Google sign-in missing or expired: run `clipvault connect`")

type Config struct {
	ProjectID    string // Device Access project id (a UUID)
	ClientID     string
	ClientSecret string
	Subscription string // projects/<cloud project>/subscriptions/<name>
	TokenFile    string // where the refresh token is kept
	Tokens       Tokens // or, if set, kept here instead
}

// Tokens keeps the sign-in somewhere other than a file. Load returns nothing when there is none.
type Tokens interface {
	Load() ([]byte, error)
	Save([]byte) error
}

// Enabled reports whether any Nest setting is present.
func (c Config) Enabled() bool {
	return c.ProjectID != "" || c.ClientID != "" || c.ClientSecret != "" || c.Subscription != ""
}

// Validate names every setting that is missing or malformed.
func (c Config) Validate() error {
	var missing []string
	for _, f := range []struct{ name, v string }{
		{"CLIPVAULT_NEST_PROJECT_ID", c.ProjectID},
		{"CLIPVAULT_NEST_CLIENT_ID", c.ClientID},
		{"CLIPVAULT_NEST_CLIENT_SECRET", c.ClientSecret},
		{"CLIPVAULT_NEST_SUBSCRIPTION", c.Subscription},
	} {
		if f.v == "" {
			missing = append(missing, f.name)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("missing %s", strings.Join(missing, ", "))
	}
	if p := strings.Split(c.Subscription, "/"); len(p) != 4 || p[0] != "projects" || p[2] != "subscriptions" {
		return fmt.Errorf("CLIPVAULT_NEST_SUBSCRIPTION must look like projects/my-project/subscriptions/clipvault")
	}
	return nil
}

type Client struct {
	cfg  Config
	http *http.Client

	Log *slog.Logger // may be nil

	// Endpoints, replaced in tests.
	TokenURL, SDMURL, PubSubURL string

	mu      sync.Mutex
	token   string
	expires time.Time
}

func New(cfg Config) *Client {
	return &Client{
		cfg:       cfg,
		http:      &http.Client{},
		TokenURL:  "https://www.googleapis.com/oauth2/v4/token",
		SDMURL:    "https://smartdevicemanagement.googleapis.com/v1",
		PubSubURL: "https://pubsub.googleapis.com/v1",
	}
}

// ---------- sign-in ----------

// AuthURL is the page where the owner picks which cameras ClipVault may use.
func (c *Client) AuthURL() string {
	q := url.Values{
		"redirect_uri":  {RedirectURI},
		"access_type":   {"offline"},
		"prompt":        {"consent"},
		"client_id":     {c.cfg.ClientID},
		"response_type": {"code"},
		"scope":         {scopes},
	}
	return "https://nestservices.google.com/partnerconnections/" + url.PathEscape(c.cfg.ProjectID) + "/auth?" + q.Encode()
}

// CodeFrom accepts either the bare code or the whole address the browser ended up on.
func CodeFrom(s string) string {
	s = strings.TrimSpace(s)
	if u, err := url.Parse(s); err == nil && u.Query().Get("code") != "" {
		return u.Query().Get("code")
	}
	return s
}

// Exchange turns a sign-in code into a refresh token and saves it.
func (c *Client) Exchange(ctx context.Context, code string) error {
	t, err := c.postToken(ctx, url.Values{
		"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {RedirectURI},
	})
	if err != nil {
		return err
	}
	if t.Refresh == "" {
		return errors.New("Google returned no refresh token; start again from the link")
	}
	b, _ := json.Marshal(savedToken{RefreshToken: t.Refresh})
	if c.cfg.Tokens != nil {
		return c.cfg.Tokens.Save(b)
	}
	if err := os.MkdirAll(filepath.Dir(c.cfg.TokenFile), 0o755); err != nil {
		return err
	}
	tmp := c.cfg.TokenFile + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, c.cfg.TokenFile)
}

type savedToken struct {
	RefreshToken string `json:"refresh_token"`
}

type tokenReply struct {
	Access  string `json:"access_token"`
	Refresh string `json:"refresh_token"`
	Expires int    `json:"expires_in"`
}

func (c *Client) postToken(ctx context.Context, form url.Values) (tokenReply, error) {
	var t tokenReply
	form.Set("client_id", c.cfg.ClientID)
	form.Set("client_secret", c.cfg.ClientSecret)
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return t, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return t, c.do(req, &t)
}

// accessToken returns a valid access token. The refresh token is read anew each time one
// is needed, so running `clipvault connect` again fixes a running server.
func (c *Client) accessToken(ctx context.Context) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token != "" && time.Now().Before(c.expires) {
		return c.token, nil
	}
	var s savedToken
	b, err := c.savedToken()
	if errors.Is(err, os.ErrNotExist) {
		return "", ErrSignIn
	} else if err != nil {
		return "", err
	}
	if err := json.Unmarshal(b, &s); err != nil || s.RefreshToken == "" {
		return "", ErrSignIn
	}
	t, err := c.postToken(ctx, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {s.RefreshToken}})
	if err != nil {
		var ae *APIError
		if errors.As(err, &ae) && strings.Contains(ae.Body, "invalid_grant") {
			return "", ErrSignIn
		}
		return "", err
	}
	c.token = t.Access
	c.expires = time.Now().Add(time.Duration(t.Expires)*time.Second - time.Minute)
	return c.token, nil
}

func (c *Client) savedToken() ([]byte, error) {
	if c.cfg.Tokens != nil {
		return c.cfg.Tokens.Load()
	}
	return os.ReadFile(c.cfg.TokenFile)
}

// ---------- requests ----------

// APIError is a non-200 answer from Google.
type APIError struct {
	Code int
	Body string
}

func (e *APIError) Error() string {
	var g struct {
		Error json.RawMessage `json:"error"`
		Desc  string          `json:"error_description"`
	}
	msg := ""
	if json.Unmarshal([]byte(e.Body), &g) == nil {
		var o struct {
			Message string `json:"message"`
		}
		if msg = g.Desc; msg == "" && json.Unmarshal(g.Error, &o) == nil {
			msg = o.Message
		}
	}
	return strings.TrimSuffix(fmt.Sprintf("Google answered %d: %s", e.Code, msg), ": ")
}

func (c *Client) do(req *http.Request, out any) error {
	res, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if err != nil {
		return err
	}
	if res.StatusCode != http.StatusOK {
		return &APIError{Code: res.StatusCode, Body: string(body)}
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(body, out)
}

func (c *Client) call(ctx context.Context, timeout time.Duration, method, u string, in, out any) error {
	tok, err := c.accessToken(ctx)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	err = c.do(req, out)
	var ae *APIError
	if errors.As(err, &ae) && ae.Code == http.StatusUnauthorized {
		c.mu.Lock()
		c.token = "" // rejected early: fetch a new one next time
		c.mu.Unlock()
	}
	return err
}

// ---------- cameras ----------

type Camera struct {
	ID     string // full resource name: enterprises/…/devices/…
	Name   string // "Front Door"
	WebRTC bool   // false = RTSP (older cameras still in the Nest app)
}

// Cameras lists every device that can stream. Google only starts publishing events
// for an account after this has been called once.
func (c *Client) Cameras(ctx context.Context) ([]Camera, error) {
	var r struct {
		Devices []struct {
			Name   string `json:"name"`
			Traits struct {
				Info struct {
					CustomName string `json:"customName"`
				} `json:"sdm.devices.traits.Info"`
				Live struct {
					Protocols []string `json:"supportedProtocols"`
				} `json:"sdm.devices.traits.CameraLiveStream"`
			} `json:"traits"`
			Parents []struct {
				DisplayName string `json:"displayName"`
			} `json:"parentRelations"`
		} `json:"devices"`
	}
	u := c.SDMURL + "/enterprises/" + url.PathEscape(c.cfg.ProjectID) + "/devices"
	if err := c.call(ctx, 15*time.Second, http.MethodGet, u, nil, &r); err != nil {
		return nil, err
	}
	var out []Camera
	for _, d := range r.Devices {
		if len(d.Traits.Live.Protocols) == 0 {
			continue // thermostats and other devices that can't stream
		}
		cam := Camera{ID: d.Name, Name: d.Traits.Info.CustomName}
		if cam.Name == "" && len(d.Parents) > 0 {
			cam.Name = d.Parents[0].DisplayName
		}
		if cam.Name == "" {
			cam.Name = "Nest camera"
		}
		for _, p := range d.Traits.Live.Protocols {
			cam.WebRTC = cam.WebRTC || p == "WEB_RTC"
		}
		out = append(out, cam)
	}
	return out, nil
}

func (c *Client) command(ctx context.Context, device, name string, params, results any) error {
	in := map[string]any{"command": "sdm.devices.commands.CameraLiveStream." + name, "params": params}
	out := struct {
		Results any `json:"results"`
	}{results}
	return c.call(ctx, 15*time.Second, http.MethodPost, c.SDMURL+"/"+device+":executeCommand", in, &out)
}
