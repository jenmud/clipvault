// Package alert sends short messages out of ClipVault: to a phone through ntfy, or to any
// program that takes a webhook.
package alert

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"time"
)

type Kind string

const (
	Problem Kind = "problem"
	Fixed   Kind = "fixed"
	Test    Kind = "test"
)

type Message struct {
	Kind  Kind
	Title string
	Text  string
}

type Config struct {
	Ntfy      string // a topic address, such as https://ntfy.sh/some-secret-name
	NtfyToken string
	Webhook   string // gets the message as JSON
}

func (c Config) Enabled() bool { return c.Ntfy != "" || c.Webhook != "" }

func (c Config) Validate() error {
	for name, v := range map[string]string{"CLIPVAULT_NTFY_URL": c.Ntfy, "CLIPVAULT_ALERT_WEBHOOK": c.Webhook} {
		if v == "" {
			continue
		}
		if u, err := url.Parse(v); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("%s must be an http or https address", name)
		}
	}
	return nil
}

var client = &http.Client{Timeout: 20 * time.Second}

// Send delivers the message everywhere it is set up to go. It succeeds if one of them took it.
func (c Config) Send(ctx context.Context, m Message) error {
	var errs []error
	sent := false
	try := func(name string, req *http.Request, err error) {
		if err == nil {
			err = do(req)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
		} else {
			sent = true
		}
	}
	if c.Ntfy != "" {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.Ntfy, bytes.NewReader([]byte(m.Text)))
		if err == nil {
			req.Header.Set("Title", mime.QEncoding.Encode("utf-8", m.Title))
			switch m.Kind {
			case Problem:
				req.Header.Set("Tags", "warning")
				req.Header.Set("Priority", "high")
			case Fixed:
				req.Header.Set("Tags", "white_check_mark")
			}
			if c.NtfyToken != "" {
				req.Header.Set("Authorization", "Bearer "+c.NtfyToken)
			}
		}
		try("ntfy", req, err)
	}
	if c.Webhook != "" {
		b, _ := json.Marshal(map[string]string{"app": "clipvault", "event": string(m.Kind), "title": m.Title, "text": m.Text})
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.Webhook, bytes.NewReader(b))
		if err == nil {
			req.Header.Set("Content-Type", "application/json")
		}
		try("webhook", req, err)
	}
	if err := errors.Join(errs...); err != nil && !sent {
		return err
	}
	return nil
}

func do(req *http.Request) error {
	res, err := client.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // the address itself can be a secret: keep it out of the log
		}
		return err
	}
	defer res.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 64<<10))
	if res.StatusCode >= 300 {
		return errors.New("answered " + res.Status)
	}
	return nil
}

// Ping tells an outside monitor that ClipVault is alive. Such a monitor can warn about the one
// thing ClipVault can't report itself: that it, or the whole machine, has stopped.
func Ping(ctx context.Context, address string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return err
	}
	return do(req)
}
