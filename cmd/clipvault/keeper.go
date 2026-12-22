package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"clipvault/internal/alert"
	"clipvault/internal/auth"
	"clipvault/internal/config"
	"clipvault/internal/health"
	"clipvault/internal/library"
	"clipvault/internal/purge"
	"clipvault/internal/recorder"
	"clipvault/internal/store"
	"clipvault/internal/web/views"
)

// keeper looks after disk space and knows what can go wrong.
type keeper struct {
	cfg     config.Config
	dir     *library.Folder
	db      *store.Store
	purger  *purge.Purger
	status  func() recorder.Status
	started time.Time
	log     *slog.Logger

	mu   sync.Mutex
	over int64 // bytes above the limit that can't be freed
	fail error
}

// limit keeps the clips within CLIPVAULT_MAX_SIZE.
func (k *keeper) limit(ctx context.Context, wake <-chan struct{}) {
	if k.cfg.MaxBytes == 0 {
		return
	}
	for {
		if k.cfg.InDatabase || k.dir.Check() == nil {
			_, over, err := k.purger.Shrink(ctx, k.cfg.MaxBytes)
			if err != nil && ctx.Err() == nil {
				k.log.Warn("making room", "err", err)
			}
			k.mu.Lock()
			k.over, k.fail = over, err
			k.mu.Unlock()
		}
		select {
		case <-ctx.Done():
			return
		case <-wake:
		case <-time.After(5 * time.Minute):
		}
	}
}

func (k *keeper) storage(context.Context) (out []health.Problem) {
	clips := k.cfg.RecordingsDir
	if k.cfg.InDatabase {
		clips = k.cfg.DataDir
	} else if err := k.dir.Check(); err != nil {
		return []health.Problem{{Key: "folder", Title: "Can't reach the recordings", Text: sentence(err.Error()) + " Nothing is being recorded.", Grace: time.Minute}}
	}
	for _, d := range []struct {
		key, name, path string
		min             int64
	}{{"disk", "recordings", clips, k.cfg.MinFree}, {"data-disk", "database", k.cfg.DataDir, min(k.cfg.MinFree, 500<<20)}} {
		if d.key == "data-disk" && k.cfg.InDatabase {
			continue // the same one
		}
		if free, err := library.Free(d.path); err == nil && free < d.min {
			text := fmt.Sprintf("%s left on the disk that holds the %s.", views.HumanBytes(free), d.name)
			if d.key == "disk" && k.cfg.MaxBytes == 0 {
				text += " Set CLIPVAULT_MAX_SIZE to have the oldest clips deleted automatically."
			}
			out = append(out, health.Problem{Key: d.key, Title: "The disk is nearly full", Text: text, Grace: 2 * time.Minute})
		}
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.fail != nil {
		out = append(out, health.Problem{Key: "shrink", Title: "Can't delete old clips", Text: sentence(k.fail.Error()), Grace: 10 * time.Minute})
	} else if k.over > 0 {
		out = append(out, health.Problem{Key: "limit", Title: "Clips are over the size limit",
			Text: fmt.Sprintf("They take up more than %s, and what is left is marked to be kept or too new to delete.", views.HumanBytes(k.cfg.MaxBytes)), Grace: 10 * time.Minute})
	}
	return out
}

func (k *keeper) cameras(ctx context.Context) (out []health.Problem) {
	st := k.status()
	if st.State == recorder.Off {
		return nil
	}
	if st.SignIn {
		return []health.Problem{{Key: "google", Title: "Signed out of Google", Text: "Nothing is being recorded. Run `clipvault connect` to sign in again."}}
	}
	if st.Offline != "" {
		return []health.Problem{{Key: "google", Title: "Can't reach Google", Text: sentence(st.Offline) + " Nothing is being recorded.", Grace: 10 * time.Minute}}
	}
	if k.cfg.InDatabase || k.dir.Check() == nil { // otherwise every clip fails, for a reason that is already reported
		for name, why := range st.Failing {
			out = append(out, health.Problem{Key: "camera " + name, Title: name + " isn't recording", Text: sentence(why)})
		}
	}
	for _, name := range st.Gone {
		out = append(out, health.Problem{Key: "gone " + name, Title: name + " has disappeared", Text: "Google no longer lists this camera. If you removed it yourself, restart ClipVault."})
	}
	if k.cfg.Quiet == 0 {
		return out
	}
	// Google doesn't say when a camera goes offline. Hearing nothing for days is the clue.
	latest := map[string]time.Time{}
	devs, err := k.db.Devices(ctx, store.Everything)
	if err != nil {
		return out
	}
	for _, d := range devs {
		latest[d.Key] = d.Latest
	}
	for dir, heard := range st.Heard {
		last := latest[dir]
		if heard.After(last) {
			last = heard
		}
		if last.IsZero() {
			last = k.started
		}
		if time.Since(last) > k.cfg.Quiet {
			name := store.DeviceName(dir)
			out = append(out, health.Problem{Key: "quiet " + dir, Title: name + " has gone quiet",
				Text: fmt.Sprintf("Nothing from it since %s. It may be offline or out of battery.", last.Local().Format("Mon 2 Jan, 3:04 PM"))})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out
}

func sentence(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return s
	}
	s = strings.ToUpper(s[:1]) + s[1:]
	if !strings.ContainsAny(s[len(s)-1:], ".!?") {
		s += "."
	}
	return s
}

func heartbeat(ctx context.Context, address string, log *slog.Logger) {
	for {
		if err := alert.Ping(ctx, address); err != nil && ctx.Err() == nil {
			log.Warn("heartbeat", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Minute):
		}
	}
}

// ---------- commands ----------

func testAlert(*slog.Logger) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if !cfg.Alerts.Enabled() {
		return errors.New("nowhere to send it: set CLIPVAULT_NTFY_URL or CLIPVAULT_ALERT_WEBHOOK")
	}
	if err := cfg.Alerts.Send(context.Background(), alert.Message{Kind: alert.Test, Title: "ClipVault test", Text: "Alerts are working."}); err != nil {
		return err
	}
	fmt.Println("Sent.")
	return nil
}

// password asks for a new password and signs everyone out.
func password(*slog.Logger) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(cfg.DataDir, 0o755); err != nil {
		return err
	}
	file := filepath.Join(cfg.DataDir, "clipvault.db")
	db, err := store.Open(file)
	if err != nil {
		return err
	}
	defer db.Close()
	in := bufio.NewReader(os.Stdin)
	st, err := os.Stdin.Stat()
	typed := err == nil && st.Mode()&os.ModeCharDevice != 0
	ask := func(prompt string) (string, error) {
		if typed {
			fmt.Print(prompt)
			hide("-echo")
			defer func() { hide("echo"); fmt.Println() }()
		}
		s, err := in.ReadString('\n')
		if s = strings.TrimRight(s, "\r\n"); s != "" {
			err = nil
		}
		return s, err
	}
	pw, err := ask(fmt.Sprintf("New password, at least %d characters: ", auth.MinLength))
	if err != nil {
		return err
	}
	if typed {
		again, err := ask("Once more: ")
		if err != nil {
			return err
		}
		if again != pw {
			return errors.New("the two don't match; nothing was changed")
		}
	}
	if err := auth.New(db).SetPassword(context.Background(), pw); err != nil {
		return err
	}
	fmt.Printf("Password set in %s. Everyone has been signed out.\n", file)
	return nil
}

func hide(echo string) {
	c := exec.Command("stty", echo)
	c.Stdin = os.Stdin
	_ = c.Run()
}
