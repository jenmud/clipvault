package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"clipvault/internal/config"
	"clipvault/internal/events"
	"clipvault/internal/ffmpeg"
	"clipvault/internal/media"
	"clipvault/internal/nest"
	"clipvault/internal/store"
	"clipvault/internal/vault"
	"clipvault/internal/web/views"
)

func openStore(cfg config.Config) (*store.Store, error) {
	if err := os.MkdirAll(cfg.DataDir, 0o755); err != nil {
		return nil, err
	}
	return store.Open(filepath.Join(cfg.DataDir, "clipvault.db"))
}

// openVault is needed in both modes: clips that are in the database stay there after switching back.
func openVault(ctx context.Context, cfg config.Config, db *store.Store, tools *media.Tools, b *events.Broker, log *slog.Logger) (*vault.Vault, error) {
	if cfg.InDatabase {
		if err := db.UseForClips(ctx); err != nil {
			return nil, err
		}
	}
	in := filepath.Join(cfg.DataDir, "incoming")
	return &vault.Vault{Store: db, Media: tools, Broker: b, Log: log, Incoming: in}, os.MkdirAll(in, 0o700)
}

// signIn keeps the Google sign-in in the database, moving it there from its old file.
func signIn(cfg *config.Config, db *store.Store) error {
	if !cfg.InDatabase {
		return nil
	}
	t := tokens{db}
	if b, err := os.ReadFile(cfg.Nest.TokenFile); err == nil {
		if err := t.Save(b); err != nil {
			return err
		}
		if err := os.Remove(cfg.Nest.TokenFile); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	cfg.Nest.Tokens = t
	return nil
}

type tokens struct{ db *store.Store }

var _ nest.Tokens = tokens{}

func (t tokens) Load() ([]byte, error) {
	v, err := t.db.Setting(context.Background(), "nest_token")
	return []byte(v), err
}

func (t tokens) Save(b []byte) error {
	return t.db.SetSetting(context.Background(), "nest_token", string(b))
}

// offline opens what the import, export and backup commands need.
func offline(log *slog.Logger, do func(ctx context.Context, cfg config.Config, db *store.Store, v *vault.Vault) error) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	db, err := openStore(cfg)
	if err != nil {
		return err
	}
	defer db.Close()
	bin, err := ffmpeg.Find(filepath.Join(cfg.DataDir, "bin"))
	if err != nil {
		return err
	}
	tools, err := media.New(filepath.Join(cfg.DataDir, "thumbs"), bin)
	if err != nil {
		return err
	}
	return do(ctx, cfg, db, &vault.Vault{Store: db, Media: tools, Broker: events.NewBroker(), Log: log, Incoming: filepath.Join(cfg.DataDir, "incoming")})
}

type tally struct{ done, there, failed int }

func (t *tally) tell(path string, added bool, err error) {
	switch {
	case err != nil:
		t.failed++
		fmt.Fprintf(os.Stderr, "%s: %v\n", path, err)
	case added:
		t.done++
		fmt.Println(path)
	default:
		t.there++
	}
}

func (t *tally) end(verb string, err error) error {
	fmt.Printf("%s %d, already there %d, failed %d.\n", verb, t.done, t.there, t.failed)
	if err == nil && t.failed > 0 {
		err = fmt.Errorf("%d failed, see above", t.failed)
	}
	return err
}

func importClips(log *slog.Logger) error {
	move := flag.Bool("move", false, "import: delete each original once its copy has been checked")
	return offline(log, func(ctx context.Context, cfg config.Config, db *store.Store, v *vault.Vault) error {
		if !cfg.InDatabase {
			return errors.New("set CLIPVAULT_STORAGE=database first, for this command and for the server")
		}
		if flag.NArg() > 1 {
			return errors.New("usage: clipvault import [-move] [folder]")
		}
		from := cfg.RecordingsDir
		if flag.NArg() == 1 {
			from = flag.Arg(0)
		}
		if err := db.UseForClips(ctx); err != nil {
			return err
		}
		var t tally
		return t.end("Imported", v.Import(ctx, from, *move, t.tell))
	})
}

func exportClips(log *slog.Logger) error {
	return offline(log, func(ctx context.Context, _ config.Config, _ *store.Store, v *vault.Vault) error {
		if flag.NArg() != 1 {
			return errors.New("usage: clipvault export folder")
		}
		var t tally
		return t.end("Exported", v.Export(ctx, flag.Arg(0), t.tell))
	})
}

func backup(*slog.Logger) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if flag.NArg() != 1 {
		return errors.New("usage: clipvault backup file.db")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	db, err := openStore(cfg)
	if err != nil {
		return err
	}
	defer db.Close()
	if err := db.Backup(ctx, flag.Arg(0)); err != nil {
		return err
	}
	st, err := os.Stat(flag.Arg(0))
	if err != nil {
		return err
	}
	fmt.Printf("Saved %s (%s). Whoever has it can see everything in it, so keep it somewhere safe.\n", flag.Arg(0), views.HumanBytes(st.Size()))
	if n, err := db.HasFiles(ctx); err == nil && n > 0 {
		fmt.Printf("%d clips are separate files and are not in it.\n", n)
	}
	return nil
}
