package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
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
	"clipvault/internal/schedule"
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

	mu     sync.Mutex
	over   int64 // bytes above the limit that can't be freed
	fail   error
	missed error // why the scheduled clean-up didn't happen
}

// plan is what the Schedule page was set to, or the settings until then.
func (k *keeper) plan(ctx context.Context) (schedule.Plan, error) {
	return schedule.Load(ctx, k.db, schedule.Default(k.cfg.Retention, k.cfg.MaxBytes))
}

// limit keeps the clips within the size limit.
func (k *keeper) limit(ctx context.Context, wake <-chan struct{}) {
	for {
		p, err := k.plan(ctx)
		var over int64
		if err == nil && p.MaxBytes > 0 {
			if !k.cfg.InDatabase && k.dir.Check() != nil {
				err = errAway
			} else {
				_, over, err = k.purger.Shrink(ctx, p.MaxBytes)
			}
		}
		if err != nil && err != errAway && ctx.Err() == nil {
			k.log.Warn("making room", "err", err)
		}
		if err != errAway { // that is reported already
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

var errAway = errors.New("the recordings can't be reached")

// clean deletes old clips at the times set on the Schedule page. A time that passed while
// ClipVault wasn't running is made up for.
func (k *keeper) clean(ctx context.Context) {
	for {
		wait := 30 * time.Second
		p, err := k.plan(ctx)
		if err == nil {
			var last schedule.Run
			if last, err = schedule.Last(ctx, k.db); err == nil && p.Due(time.Now(), last.At) {
				_, err = p.Clean(ctx, k.db, k.purger)
			}
		}
		if err != nil && ctx.Err() == nil {
			k.log.Warn("scheduled clean-up", "err", err)
			wait = 10 * time.Minute
		}
		k.mu.Lock()
		k.missed = err
		k.mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

func (k *keeper) storage(ctx context.Context) (out []health.Problem) {
	clips := k.cfg.RecordingsDir
	if k.cfg.InDatabase {
		clips = k.cfg.DataDir
	} else if err := k.dir.Check(); err != nil {
		return []health.Problem{{Key: "folder", Title: "Can't reach the recordings", Text: sentence(err.Error()) + " Nothing is being recorded.", Grace: time.Minute}}
	}
	p, err := k.plan(ctx)
	if err != nil {
		k.log.Warn("reading the schedule", "err", err)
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
			if d.key == "disk" && p.MaxBytes == 0 {
				text += " Set a size limit on the Schedule page to have the oldest clips deleted automatically."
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
			Text: fmt.Sprintf("They take up more than %s, and what is left is marked to be kept or too new to delete.", views.HumanBytes(p.MaxBytes)), Grace: 10 * time.Minute})
	}
	if k.missed != nil {
		out = append(out, health.Problem{Key: "clean-up", Title: "The scheduled clean-up didn't happen", Text: sentence(k.missed.Error()) + " It is tried again every 10 minutes.", Grace: 15 * time.Minute})
	}
	return out
}

func (k *keeper) cameras(ctx context.Context) (out []health.Problem) {
	st := k.status()
	if st.State == recorder.Off {
		return nil
	}
	lost := "Nothing is being recorded."
	if !st.On {
		lost = "Watching live doesn't work until then."
	}
	if st.SignIn {
		return []health.Problem{{Key: "google", Title: "Signed out of Google", Text: lost + " Run `clipvault connect` to sign in again."}}
	}
	if st.Offline != "" {
		return []health.Problem{{Key: "google", Title: "Can't reach Google", Text: sentence(st.Offline) + " " + lost, Grace: 10 * time.Minute}}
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
	devs, err := k.db.Devices(ctx, store.All)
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

// openUsers opens the database for the commands about users.
func openUsers() (*store.Store, *auth.Auth, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, nil, err
	}
	if err := os.MkdirAll(cfg.DataDir, 0o755); err != nil {
		return nil, nil, err
	}
	db, err := store.Open(filepath.Join(cfg.DataDir, "clipvault.db"))
	if err != nil {
		return nil, nil, err
	}
	return db, auth.New(db), nil
}

// newPassword asks twice at a terminal, or reads one line of what is piped in.
func newPassword() (string, error) {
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
	if err != nil || !typed {
		return pw, err
	}
	again, err := ask("Once more: ")
	if err == nil && again != pw {
		err = errors.New("the two don't match; nothing was changed")
	}
	return pw, err
}

// password sets a user's password: clipvault password [NAME]. Without a name it is the first
// admin's, who is created if need be, so this is also the way back in when nobody can sign in.
func password(*slog.Logger) error {
	db, door, err := openUsers()
	if err != nil {
		return err
	}
	defer db.Close()
	ctx, name := context.Background(), store.FirstUser
	if flag.NArg() > 0 {
		name = auth.Name(flag.Arg(0))
	}
	_, err = db.User(ctx, name)
	missing := errors.Is(err, store.ErrNotFound)
	if missing && flag.NArg() > 0 {
		return fmt.Errorf("there is no user %q; add one with: clipvault user add NAME", flag.Arg(0))
	}
	if err != nil && !missing {
		return err
	}
	pw, err := newPassword()
	if err != nil {
		return err
	}
	if missing {
		if err := door.Add(ctx, name, pw, true); err != nil {
			return err
		}
		fmt.Printf("Created the admin %q. Sign in with that name.\n", name)
		return nil
	}
	if err := door.SetPassword(ctx, name, pw); err != nil {
		return err
	}
	fmt.Printf("Password changed for %q, who has been signed out everywhere.\n", name)
	return nil
}

// users lists, adds and removes them: clipvault user [list | add [-admin] NAME | remove NAME].
func users(*slog.Logger) error {
	db, door, err := openUsers()
	if err != nil {
		return err
	}
	defer db.Close()
	ctx := context.Background()
	usage := errors.New("use: clipvault user list, clipvault user add [-admin] NAME, or clipvault user remove NAME")
	switch args := flag.Args(); {
	case len(args) == 0 || (args[0] == "list" && len(args) == 1):
		list, err := db.Users(ctx)
		if err != nil {
			return err
		}
		for _, u := range list {
			kind := "can watch"
			if u.Admin {
				kind = "admin"
			}
			fmt.Printf("%-24s %-10s since %s\n", u.Name, kind, u.Created.Format("2 Jan 2006"))
		}
		if len(list) == 0 {
			fmt.Println("There are no users yet. Create the first admin with: clipvault password")
		}
		return nil
	case args[0] == "add":
		f := flag.NewFlagSet("user add", flag.ContinueOnError)
		admin := f.Bool("admin", false, "may delete and keep clips, and manage users")
		if err := f.Parse(args[1:]); err != nil {
			return err
		}
		if f.NArg() != 1 {
			return usage
		}
		if auth.Name(f.Arg(0)) == "" {
			return auth.ErrName
		}
		pw, err := newPassword()
		if err != nil {
			return err
		}
		if err := door.Add(ctx, f.Arg(0), pw, *admin); err != nil {
			return err
		}
		fmt.Printf("Added %q.\n", auth.Name(f.Arg(0)))
		return nil
	case args[0] == "remove" && len(args) == 2:
		switch err := db.RemoveUser(ctx, auth.Name(args[1])); {
		case errors.Is(err, store.ErrNotFound):
			return fmt.Errorf("there is no user %q", args[1])
		case err != nil:
			return err
		}
		fmt.Printf("Removed %q, who has been signed out.\n", auth.Name(args[1]))
		return nil
	}
	return usage
}

func hide(echo string) {
	c := exec.Command("stty", echo)
	c.Stdin = os.Stdin
	_ = c.Run()
}
