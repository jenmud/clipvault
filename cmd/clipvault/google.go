package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"time"

	"clipvault/internal/config"
	"clipvault/internal/ghome"
	"clipvault/internal/health"
	"clipvault/internal/library"
	"clipvault/internal/recorder"
	"clipvault/internal/store"
	"clipvault/internal/vault"
)

func newSync(cfg config.Config, db *store.Store, dir *library.Folder, box *vault.Vault, log *slog.Logger) *ghome.Sync {
	s := &ghome.Sync{Settings: db, Root: cfg.RecordingsDir, Folder: recorder.Folder, Check: dir.Check, Log: log, New: ghome.New}
	if cfg.InDatabase {
		s.Root, s.Check = box.Incoming, nil
		s.Saved = func() { box.Sweep(context.Background()) }
	}
	return s
}

func googleClips(s *ghome.Sync, status func() recorder.Status) func(context.Context) []health.Problem {
	return func(ctx context.Context) []health.Problem {
		st := status()
		if p := s.Problem(); p != "" {
			next := " ClipVault's own recordings go on."
			if !st.On {
				next = " Nothing new is being saved: Record events is off."
			}
			return []health.Problem{{Key: "google clips", Title: "Can't fetch Google's clips", Text: sentence(p) + next, Grace: 30 * time.Minute}}
		}
		if st.State == recorder.Off || st.On {
			return nil
		}
		if a, err := ghome.Load(ctx, s.Settings); err == nil && a.Token == "" {
			return []health.Problem{{Key: "no clips", Title: "No clips are being saved", Text: "Turn on Record events at the top of the page, or run `clipvault google` to fetch the clips Google records.", Grace: time.Minute}}
		}
		return nil
	}
}

// google signs in to the account that ClipVault fetches Google's own clips with.
func google(*slog.Logger) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	db, err := openStore(cfg)
	if err != nil {
		return err
	}
	defer db.Close()
	switch flag.Arg(0) {
	case "":
	case "off":
		if err := ghome.Save(ctx, db, ghome.Account{}); err != nil {
			return err
		}
		fmt.Println("Off. Clips that were fetched stay. Also sign the device out at https://myaccount.google.com/device-activity")
		return nil
	default:
		return errors.New("usage: clipvault google [off]")
	}
	fmt.Print(`This lets ClipVault fetch the clips Google recorded. It is not an official way in and may stop
working. The key it saves opens the WHOLE Google account, so don't use your own: make a new
Google account, and invite it to your home in the Google Home app.

1. In a private browser window, open https://accounts.google.com/EmbeddedSetup
2. Sign in with the new account and choose "I agree". The page may then keep loading: that's fine.
3. Open the developer tools (F12), then Storage or Application, Cookies, accounts.google.com.
4. Copy the value of the cookie oauth_token. It starts with oauth2_4/ and works once, for a few minutes.

Email of that account: `)
	in := bufio.NewReader(os.Stdin)
	email, err := in.ReadString('\n')
	if email = strings.TrimSpace(email); !strings.Contains(email, "@") {
		return errors.Join(errors.New("that is not an email address"), err)
	}
	fmt.Print("oauth_token (it doesn't show): ")
	hide("-echo")
	cookie, err := in.ReadString('\n')
	hide("echo")
	fmt.Println()
	if cookie = strings.TrimSpace(cookie); cookie == "" {
		return errors.Join(errors.New("no oauth_token was given"), err)
	}
	c := ghome.New(ghome.Account{})
	if err := c.SignIn(ctx, email, cookie); err != nil {
		return err
	}
	cams, err := c.Cameras(ctx)
	if err != nil {
		return err
	}
	if len(cams) == 0 {
		return errors.New("signed in, but this account sees no Nest cameras: invite it to your home in Google Home, accept the invitation, and try again")
	}
	if err := ghome.Save(ctx, db, c.Account); err != nil {
		return err
	}
	fmt.Printf("\nConnected. Clips will be fetched from %d camera(s), starting with the last 24 hours:\n", len(cams))
	for _, cam := range cams {
		fmt.Println("  " + cam.Name)
	}
	fmt.Println("A running ClipVault starts within 10 minutes. To stop: clipvault google off")
	return nil
}
