// Command clipvault records Nest cameras and serves a web UI for the clips.
//
//	clipvault                          run the recorder and the web page
//	clipvault password                 set the password for the web page
//	clipvault testalert                send a test message to your phone or webhook
//	clipvault connect                  sign in to Google and list the cameras
//	clipvault google                   also fetch the clips Google recorded (unofficial)
//	clipvault record "Front Door" 15s  save one clip now, to test the setup
//	clipvault import -move [folder]    move clips into the database (with CLIPVAULT_STORAGE=database)
//	clipvault export folder            write the clips in the database out as files
//	clipvault backup file.db           copy the database, also while ClipVault runs
//	clipvault analyze clip.mp4         print what is found in a clip, as JSON
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"clipvault/internal/auth"
	"clipvault/internal/config"
	"clipvault/internal/events"
	"clipvault/internal/ffmpeg"
	"clipvault/internal/health"
	"clipvault/internal/library"
	"clipvault/internal/media"
	"clipvault/internal/nest"
	"clipvault/internal/purge"
	"clipvault/internal/recorder"
	"clipvault/internal/scanner"
	"clipvault/internal/vault"
	"clipvault/internal/vision"
	"clipvault/internal/web"
)

func main() {
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level()}))
	cmd := ""
	if len(os.Args) > 1 && !strings.HasPrefix(os.Args[1], "-") {
		cmd = os.Args[1]
		os.Args = append(os.Args[:1], os.Args[2:]...)
	}
	do, ok := map[string]func(*slog.Logger) error{
		"": run, "connect": connect, "google": google, "record": recordOnce, "analyze": analyze, "password": password, "user": users, "testalert": testAlert,
		"import": importClips, "export": exportClips, "backup": backup,
	}[cmd]
	if !ok {
		fmt.Fprintf(os.Stderr, "clipvault: there is no command %q; try password, user, testalert, connect, google, record, import, export, backup or analyze\n", cmd)
		os.Exit(2)
	}
	if err := do(log); err != nil {
		log.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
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

	if err := signIn(&cfg, db); err != nil {
		return err
	}
	dir := library.New(cfg.RecordingsDir, db.SomePaths)
	if cfg.InDatabase {
		dir.Unused = func() bool { n, err := db.HasFiles(ctx); return err == nil && n == 0 }
	}
	if err := dir.Check(); err != nil {
		log.Warn("recordings", "err", err) // start anyway: the drive may turn up, and someone has to say so
	}

	ffmpegPath, err := ffmpeg.Find(filepath.Join(cfg.DataDir, "bin"))
	if err != nil {
		return fmt.Errorf("ffmpeg: %w", err)
	}
	tools, err := media.New(filepath.Join(cfg.DataDir, "thumbs"), ffmpegPath)
	if err != nil {
		return err
	}
	if !tools.HasFFmpeg() {
		log.Warn("ffmpeg not found: no thumbnails, durations or search for people")
	}

	broker := events.NewBroker()
	scan := scanner.New(dir, db, tools, broker, cfg.Settle, log)
	purger := purge.New(dir, db, broker, cfg.MinRetention, log)

	box, err := openVault(ctx, cfg, db, tools, broker, log)
	if err != nil {
		return err
	}
	box.Clean()
	go box.Run(ctx)
	if cfg.InDatabase {
		if n, err := db.HasFiles(ctx); err == nil && n > 0 {
			log.Warn("some clips are still separate files: run `clipvault import -move` to bring them in", "clips", n)
		}
	}

	var rec *recorder.Recorder // nil when Nest isn't set up: ClipVault then only shows the folder
	recDone := make(chan struct{})
	if cfg.Nest.Enabled() {
		if err := cfg.Nest.Validate(); err != nil {
			return fmt.Errorf("nest: %w", err)
		}
		rec = newRecorder(cfg, dir, tools, box, broker, log)
		on, err := db.Setting(ctx, recorder.Setting)
		if err != nil {
			return err
		}
		rec.SetRecording(on == "1")
		if on != "1" {
			log.Info("recording events is off: turn it on at the top of the page")
		}
		go func() { defer close(recDone); rec.Run(ctx) }()
	} else {
		close(recDone)
		log.Info("nest recording is off: set CLIPVAULT_NEST_* to turn it on")
	}

	gsync := newSync(cfg, db, dir, box, log)
	gsync.Changed = func() { broker.Publish(events.Event{Kind: events.Status}) }
	gsync.Moved = func() { broker.Publish(events.Event{Kind: events.Fetching}) }
	go gsync.Run(ctx)
	k := &keeper{cfg: cfg, dir: dir, db: db, purger: purger, status: rec.Status, started: time.Now(), log: log}
	go k.limit(ctx, newClips(ctx, broker))
	go k.clean(ctx)
	monitor := &health.Monitor{
		Checks: []func(context.Context) []health.Problem{k.storage, k.cameras, googleClips(gsync, rec.Status)}, Store: db, Log: log,
		Changed: func() { broker.Publish(events.Event{Kind: events.Status}) },
	}
	if cfg.Alerts.Enabled() {
		monitor.Send = cfg.Alerts.Send
	} else {
		log.Info("alerts are off: problems only show on the page. Set CLIPVAULT_NTFY_URL or CLIPVAULT_ALERT_WEBHOOK")
	}
	go monitor.Run(ctx)
	if cfg.Heartbeat != "" {
		go heartbeat(ctx, cfg.Heartbeat, log)
	}

	door := auth.New(db)
	door.Tunnel = cfg.Tunnel
	if !cfg.Auth {
		log.Warn("the web page asks for no password (CLIPVAULT_AUTH=off)")
	} else if set, err := door.Ready(ctx); err != nil {
		return err
	} else if !set {
		log.Warn("no password set yet: run `clipvault password`")
	}
	srv := web.New(cfg, db, broker, purger, door, rec.Status, monitor.Problems, log)
	if rec != nil {
		srv.Live = rec
	}
	srv.Google = gsync
	go srv.TrackVersion(ctx)

	switch {
	case !cfg.Vision:
		log.Info("vision is off")
	case !tools.HasFFmpeg():
		log.Warn("vision needs ffmpeg: clips are not searched for people and faces")
	default:
		log.Info("vision", "fps", cfg.VisionFPS, "threads", cfg.VisionThreads)
		if n, err := db.LookAgain(ctx, vision.Version); err != nil {
			log.Error("could not queue clips to be searched again", "err", err)
		} else if n > 0 {
			log.Info("the search has improved: going through earlier clips again", "clips", n)
		}
		w := &vision.Worker{
			Queue: db, Command: vision.Self(ffmpegPath, cfg.VisionFPS, cfg.VisionThreads), Log: log,
			Done:  func(id int64) { broker.Publish(events.Event{Kind: events.Updated, IDs: []int64{id}}) },
			Local: box.Local,
		}
		go w.Run(ctx, newClips(ctx, broker))
	}

	// Index what's already there, then follow the folder.
	go func() {
		if cfg.InDatabase {
			return
		}
		if err := scan.Scan(ctx); err != nil && ctx.Err() == nil {
			log.Error("initial scan", "err", err)
		}
		if err := scan.Watch(ctx, cfg.Rescan); err != nil {
			log.Error("watcher stopped", "err", err)
		}
	}()

	httpSrv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutdown)
	}()

	where := cfg.RecordingsDir
	if cfg.InDatabase {
		where = filepath.Join(cfg.DataDir, "clipvault.db")
	}
	log.Info("clipvault listening", "addr", cfg.Addr, "recordings", where, "webhook", cfg.WebhookToken != "")
	if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	select { // let clips in progress be saved
	case <-recDone:
	case <-time.After(30 * time.Second):
	}
	return nil
}

func newRecorder(cfg config.Config, dir *library.Folder, tools *media.Tools, box *vault.Vault, b *events.Broker, log *slog.Logger) *recorder.Recorder {
	opt := recorder.Options{Root: cfg.RecordingsDir, Length: cfg.ClipLength, Max: cfg.ClipMax, Triggers: cfg.Triggers, Check: dir.Check,
		Preroll: cfg.Preroll, PrerollCameras: cfg.PrerollCameras}
	if cfg.InDatabase {
		opt.Root, opt.Check = box.Incoming, nil
		// Stopping the server mustn't stop this. If it fails, the clip waits in the folder.
		opt.Saved = func(string) { box.Sweep(context.Background()) }
	}
	n := nest.New(cfg.Nest)
	n.Log = log
	return recorder.New(opt, n, tools, b, log)
}

// newClips signals whenever the library gains clips.
func newClips(ctx context.Context, b *events.Broker) <-chan struct{} {
	ch, stop := b.Subscribe()
	wake := make(chan struct{}, 1)
	go func() {
		defer stop()
		for {
			select {
			case <-ctx.Done():
				return
			case e := <-ch:
				if e.Kind != events.Added && e.Kind != events.Refresh {
					continue
				}
				select {
				case wake <- struct{}{}:
				default:
				}
			}
		}
	}()
	return wake
}

// analyze looks at one clip. The server runs it as a separate, low-priority process.
func analyze(*slog.Logger) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if flag.NArg() != 1 {
		return errors.New("usage: clipvault analyze clip.mp4")
	}
	_ = syscall.Setpriority(syscall.PRIO_PROCESS, 0, 15) // recording and the page come first
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	bin, err := ffmpeg.Find(filepath.Join(cfg.DataDir, "bin"))
	if err != nil {
		return err
	}
	if bin == "" {
		return errors.New("ffmpeg not found")
	}
	r, err := vision.Analyze(ctx, bin, flag.Arg(0), cfg.VisionFPS, cfg.VisionThreads)
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(r)
}

// connect walks through Google's sign-in and saves the result.
func connect(*slog.Logger) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if err := cfg.Nest.Validate(); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	db, err := openStore(cfg)
	if err != nil {
		return err
	}
	defer db.Close()
	if err := signIn(&cfg, db); err != nil {
		return err
	}
	c := nest.New(cfg.Nest)
	fmt.Printf(`1. Open this link in any browser, tick your cameras and sign in:

%s

2. You end up on google.com. Copy the whole address from the address bar and paste it here.

Address: `, c.AuthURL())
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil && line == "" {
		return err
	}
	if err := c.Exchange(ctx, nest.CodeFrom(line)); err != nil {
		return err
	}
	cams, err := c.Cameras(ctx) // also tells Google to start sending events
	if err != nil {
		return err
	}
	fmt.Printf("\nConnected. %d camera(s):\n", len(cams))
	for _, cam := range cams {
		kind := "RTSP"
		if cam.WebRTC {
			kind = "WebRTC"
		}
		fmt.Printf("  %s (%s)\n", cam.Name, kind)
	}
	return nil
}

// recordOnce saves one clip without waiting for an event.
func recordOnce(log *slog.Logger) error {
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	if err := cfg.Nest.Validate(); err != nil {
		return err
	}
	if flag.NArg() < 1 {
		return errors.New(`usage: clipvault record "Front Door" [15s]`)
	}
	length := 15 * time.Second
	if flag.NArg() > 1 {
		if length, err = time.ParseDuration(flag.Arg(1)); err != nil || length <= 0 {
			return fmt.Errorf("bad length %q, try 15s", flag.Arg(1))
		}
	}
	bin, err := ffmpeg.Find(filepath.Join(cfg.DataDir, "bin"))
	if err != nil {
		return err
	}
	db, err := openStore(cfg)
	if err != nil {
		return err
	}
	defer db.Close()
	if err := signIn(&cfg, db); err != nil {
		return err
	}
	dir := library.New(cfg.RecordingsDir, db.SomePaths)
	tools, err := media.New(filepath.Join(cfg.DataDir, "thumbs"), bin)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	box, err := openVault(ctx, cfg, db, tools, events.NewBroker(), log)
	if err != nil {
		return err
	}
	path, err := newRecorder(cfg, dir, tools, box, events.NewBroker(), log).Once(ctx, flag.Arg(0), length)
	if err == nil {
		fmt.Println("Saved", path)
	}
	return err
}

func level() slog.Level {
	if os.Getenv("CLIPVAULT_DEBUG") != "" {
		return slog.LevelDebug
	}
	return slog.LevelInfo
}
