// Package config loads clipvault settings from flags and environment variables.
package config

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"clipvault/internal/alert"
	"clipvault/internal/nest"
)

type Config struct {
	Addr          string        // HTTP listen address
	RecordingsDir string        // root folder that holds the camera clips
	DataDir       string        // where the SQLite DB and thumbnails live
	InDatabase    bool          // keep clips in the SQLite DB instead of RecordingsDir
	WebhookToken  string        // bearer token for the purge webhook (empty = webhook disabled)
	Retention     time.Duration // default age for purges (clips older than this are deleted)
	MinRetention  time.Duration // safety floor: a webhook can never purge anything younger than this
	Settle        time.Duration // how long a file must be quiet before it is indexed
	Rescan        time.Duration // full reconcile interval (catches anything the watcher missed)
	PageSize      int           // clips per device before "Load more"

	Nest       nest.Config           // Google Device Access; recording is off when empty
	Triggers   map[nest.Trigger]bool // camera events that start a clip
	ClipLength time.Duration         // keep recording this long after the last event
	ClipMax    time.Duration         // longest single clip

	Preroll        time.Duration // start clips this long before the event; 0 = off
	PrerollCameras []string      // cameras whose stream stays open for that, or "all"

	Vision        bool    // look for people, faces, vehicles and animals in clips
	VisionFPS     float64 // pictures examined per second of video
	VisionThreads int     // processor cores to use for it

	Auth      bool          // ask people to sign in
	Tunnel    string        // host of cloudflared, trusted to say who a visitor is
	MaxBytes  int64         // delete the oldest clips above this size; 0 = no limit
	MinFree   int64         // warn when the disk has less room than this
	Quiet     time.Duration // warn when a camera reports nothing for this long; 0 = never
	Alerts    alert.Config
	Heartbeat string // an address to call every five minutes while running
}

// Load reads flags first, falling back to CLIPVAULT_* environment variables.
func Load() (Config, error) {
	c := Config{}
	flag.StringVar(&c.Addr, "addr", env("CLIPVAULT_ADDR", ":8090"), "HTTP listen address")
	flag.StringVar(&c.RecordingsDir, "recordings", env("CLIPVAULT_RECORDINGS_DIR", "/run/media/home-assistance/www/recordings"), "folder containing camera recordings")
	flag.StringVar(&c.DataDir, "data", env("CLIPVAULT_DATA_DIR", "./data"), "folder for the SQLite database and thumbnails")
	flag.StringVar(&c.WebhookToken, "webhook-token", env("CLIPVAULT_WEBHOOK_TOKEN", ""), "bearer token required by the purge webhook")
	flag.DurationVar(&c.Retention, "retention", envDur("CLIPVAULT_RETENTION", 14*24*time.Hour), "default purge age")
	flag.DurationVar(&c.MinRetention, "min-retention", envDur("CLIPVAULT_MIN_RETENTION", 24*time.Hour), "never purge clips younger than this")
	flag.DurationVar(&c.Settle, "settle", envDur("CLIPVAULT_SETTLE", 10*time.Second), "quiet period before a new file is indexed")
	flag.DurationVar(&c.Rescan, "rescan", envDur("CLIPVAULT_RESCAN", 10*time.Minute), "full rescan interval (0 disables)")
	flag.IntVar(&c.PageSize, "page-size", envInt("CLIPVAULT_PAGE_SIZE", 12), "clips shown per device before Load more")
	flag.DurationVar(&c.ClipLength, "clip-length", envDur("CLIPVAULT_CLIP_LENGTH", time.Minute), "keep recording this long after the last camera event")
	flag.DurationVar(&c.ClipMax, "clip-max", envDur("CLIPVAULT_CLIP_MAX", nest.MaxStream), "longest single clip")
	flag.Parse()

	// Only from the environment: flags show up in the process list.
	c.Nest = nest.Config{
		ProjectID:    env("CLIPVAULT_NEST_PROJECT_ID", ""),
		ClientID:     env("CLIPVAULT_NEST_CLIENT_ID", ""),
		ClientSecret: env("CLIPVAULT_NEST_CLIENT_SECRET", ""),
		Subscription: env("CLIPVAULT_NEST_SUBSCRIPTION", ""),
		TokenFile:    filepath.Join(c.DataDir, "nest-token.json"),
	}
	var err error
	if c.MaxBytes, err = size(env("CLIPVAULT_MAX_SIZE", "0")); err != nil {
		return c, fmt.Errorf("CLIPVAULT_MAX_SIZE: %w", err)
	}
	if c.MinFree, err = size(env("CLIPVAULT_MIN_FREE", "5GB")); err != nil {
		return c, fmt.Errorf("CLIPVAULT_MIN_FREE: %w", err)
	}
	if c.Quiet, err = time.ParseDuration(env("CLIPVAULT_QUIET_ALERT", "48h")); err != nil || c.Quiet < 0 {
		return c, fmt.Errorf("CLIPVAULT_QUIET_ALERT must be a time such as 48h, or 0 for never")
	}
	switch s := env("CLIPVAULT_STORAGE", "files"); s {
	case "files", "database":
		c.InDatabase = s == "database"
	default:
		return c, fmt.Errorf("CLIPVAULT_STORAGE must be files or database, not %q", s)
	}
	switch a := env("CLIPVAULT_AUTH", "on"); a {
	case "on", "off":
		c.Auth = a == "on"
	default:
		return c, fmt.Errorf("CLIPVAULT_AUTH must be on or off, not %q", a)
	}
	c.Tunnel = env("CLIPVAULT_TUNNEL_HOST", "")
	c.Alerts = alert.Config{Ntfy: env("CLIPVAULT_NTFY_URL", ""), NtfyToken: env("CLIPVAULT_NTFY_TOKEN", ""), Webhook: env("CLIPVAULT_ALERT_WEBHOOK", "")}
	if err := c.Alerts.Validate(); err != nil {
		return c, err
	}
	c.Heartbeat = env("CLIPVAULT_HEARTBEAT_URL", "")
	c.Vision = env("CLIPVAULT_VISION", "on") != "off"
	c.VisionThreads = min(max(envInt("CLIPVAULT_VISION_THREADS", runtime.NumCPU()/2), 1), runtime.NumCPU())
	fps, err := strconv.ParseFloat(env("CLIPVAULT_VISION_FPS", "4"), 64)
	if err != nil || !(fps >= 1 && fps <= 15) {
		return c, fmt.Errorf("CLIPVAULT_VISION_FPS must be between 1 and 15")
	}
	c.VisionFPS = fps
	c.Triggers = map[nest.Trigger]bool{}
	for _, t := range strings.Split(env("CLIPVAULT_NEST_EVENTS", "person,motion,doorbell"), ",") {
		switch t := nest.Trigger(strings.ToLower(strings.TrimSpace(t))); t {
		case nest.Person, nest.Motion, nest.Doorbell, nest.Sound:
			c.Triggers[t] = true
		default:
			return c, fmt.Errorf("CLIPVAULT_NEST_EVENTS: unknown event %q (use person, motion, doorbell, sound)", t)
		}
	}
	if c.ClipMax <= 0 || c.ClipMax > nest.MaxStream {
		return c, fmt.Errorf("clip-max must be between 1s and %s", nest.MaxStream)
	}
	if c.Preroll, err = time.ParseDuration(env("CLIPVAULT_PREROLL", "0")); err != nil || c.Preroll < 0 || c.Preroll > 30*time.Second {
		return c, fmt.Errorf("CLIPVAULT_PREROLL must be a time up to 30s, such as 3s, or 0 for off")
	}
	for _, n := range strings.Split(env("CLIPVAULT_PREROLL_CAMERAS", ""), ",") {
		if n = strings.TrimSpace(n); n != "" {
			c.PrerollCameras = append(c.PrerollCameras, n)
		}
	}
	if c.Preroll > 0 && len(c.PrerollCameras) == 0 { // not all by default: it drains batteries
		return c, fmt.Errorf("CLIPVAULT_PREROLL needs CLIPVAULT_PREROLL_CAMERAS: name the cameras that are plugged in, or all")
	}
	if c.ClipLength <= 0 || c.ClipLength > c.ClipMax {
		return c, fmt.Errorf("clip-length must be between 1s and clip-max (%s)", c.ClipMax)
	}

	if c.RecordingsDir == "" {
		return c, fmt.Errorf("recordings dir is required")
	}
	if c.PageSize < 1 {
		c.PageSize = 12
	}
	if c.Retention < c.MinRetention {
		return c, fmt.Errorf("retention (%s) is shorter than min-retention (%s)", c.Retention, c.MinRetention)
	}
	return c, nil
}

// size reads "200GB", "1.5 TB" or a plain number of bytes.
func size(s string) (int64, error) {
	t := strings.TrimSuffix(strings.ToUpper(strings.ReplaceAll(s, " ", "")), "B")
	unit := 1.0
	if i := strings.IndexAny(t, "KMGT"); i >= 0 && i == len(t)-1 {
		unit = float64(int64(1) << (10 * (1 + strings.IndexByte("KMGT", t[i]))))
		t = t[:i]
	}
	n, err := strconv.ParseFloat(t, 64)
	if err != nil || !(n >= 0) || n*unit > 1<<60 {
		return 0, fmt.Errorf("%q is not a size, try 200GB", s)
	}
	return int64(n * unit), nil
}

func env(k, def string) string {
	if v, ok := os.LookupEnv(k); ok && v != "" {
		return v
	}
	return def
}

func envDur(k string, def time.Duration) time.Duration {
	if v := os.Getenv(k); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			return d
		}
	}
	return def
}

func envInt(k string, def int) int {
	if v := os.Getenv(k); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}
