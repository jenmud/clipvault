// Package web serves the clip browser UI, media files and the purge webhook.
package web

import (
	"context"
	"crypto/subtle"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"mime"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/starfederation/datastar-go/datastar"

	"clipvault/internal/auth"
	"clipvault/internal/config"
	"clipvault/internal/events"
	"clipvault/internal/health"
	"clipvault/internal/purge"
	"clipvault/internal/recorder"
	"clipvault/internal/store"
	"clipvault/internal/web/views"
)

//go:embed assets
var assets embed.FS

type Server struct {
	cfg     config.Config
	store   *store.Store
	broker  *events.Broker
	purger  *purge.Purger
	status  func() recorder.Status
	wrong   func() []health.Problem
	auth    *auth.Auth
	log     *slog.Logger
	version atomic.Int64 // bumps on every library change so reconnecting tabs know to resync
}

func New(cfg config.Config, st *store.Store, b *events.Broker, p *purge.Purger, a *auth.Auth, status func() recorder.Status, problems func() []health.Problem, log *slog.Logger) *Server {
	s := &Server{cfg: cfg, store: st, broker: b, purger: p, auth: a, status: status, wrong: problems, log: log}
	s.version.Store(time.Now().UnixMilli())
	return s
}

// TrackVersion keeps the library version current; run it in a goroutine.
func (s *Server) TrackVersion(ctx context.Context) {
	ch, cancel := s.broker.Subscribe()
	defer cancel()
	for {
		select {
		case <-ctx.Done():
			return
		case ev := <-ch:
			if ev.Kind != events.Status {
				s.version.Add(1)
			}
		}
	}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	static, _ := fs.Sub(assets, "assets")
	mux.Handle("GET /assets/", http.StripPrefix("/assets/", cacheFor(24*time.Hour, http.FileServerFS(static))))

	mux.HandleFunc("GET /{$}", s.home)
	mux.HandleFunc("GET /sse/live", s.live)
	mux.HandleFunc("GET /devices/{slug}/more", s.more)
	mux.HandleFunc("GET /clips/{id}/play", s.play)
	mux.HandleFunc("GET /media/{id}", s.media)
	mux.HandleFunc("GET /thumbs/{id}", s.thumb)
	mux.HandleFunc("GET /clips/{id}/tracks", s.tracks)
	mux.HandleFunc("GET /faces/{id}", s.face)
	mux.HandleFunc("POST /clips/{id}/keep", s.keep)
	mux.HandleFunc("GET /login", s.loginPage)
	mux.HandleFunc("POST /login", s.login)
	mux.HandleFunc("POST /logout", s.logout)
	mux.HandleFunc("POST /api/webhooks/purge", s.purgeHook)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok") })
	return logRequests(s.log, s.guard(mux))
}

// ---------- pages ----------

func (s *Server) home(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	vm, err := s.library(r.Context(), store.ParseFilter(q.Get("seen")))
	if err != nil {
		s.fail(w, err)
		return
	}
	vm.Camera = "all"
	for _, d := range vm.Devices {
		if d.Slug() == q.Get("cam") {
			vm.Camera = d.Slug()
		}
	}
	vm.Version = s.version.Load()
	vm.Status = s.status()
	vm.Problems = s.wrong()
	s.render(w, r, http.StatusOK, views.Page(vm))
}

// signals are the page's state, which Datastar sends along with every request.
type signals struct {
	Ver  int64  `json:"ver"`
	Seen string `json:"seen"`
}

func seenBy(r *http.Request) store.Filter {
	var sig signals
	_ = datastar.ReadSignals(r, &sig)
	return store.ParseFilter(sig.Seen)
}

func (s *Server) library(ctx context.Context, f store.Filter) (views.LibraryVM, error) {
	vm := views.LibraryVM{Seen: f, Vision: s.cfg.Vision, Limit: s.cfg.MaxBytes, Auth: s.cfg.Auth}
	var err error
	if vm.Totals, err = s.store.Totals(ctx); err != nil {
		return vm, err
	}
	if vm.Devices, err = s.store.Devices(ctx, f); err != nil {
		return vm, err
	}
	vm.Retention = s.cfg.Retention
	for _, d := range vm.Devices {
		clips, err := s.store.ClipsByDevice(ctx, f, d.Key, store.Cursor{}, s.cfg.PageSize)
		if err != nil {
			return vm, err
		}
		vm.Sections = append(vm.Sections, views.Section{Device: d, Clips: clips, HasMore: d.Count > len(clips)})
	}
	return vm, nil
}

// live is a long-lived Datastar SSE stream that pushes library changes to the page.
func (s *Server) live(w http.ResponseWriter, r *http.Request) {
	var sig signals
	_ = datastar.ReadSignals(r, &sig)
	f := store.ParseFilter(sig.Seen)
	ch, cancel := s.broker.Subscribe()
	defer cancel()

	sse := datastar.NewSSE(w, r)
	if sig.Ver != s.version.Load() {
		// tab was asleep or the server restarted: resync everything
		if err := s.pushRefresh(r.Context(), sse, f); err != nil {
			return
		}
	}
	if err := s.pushStatus(sse); err != nil {
		return
	}
	keepalive := time.NewTicker(25 * time.Second)
	defer keepalive.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-keepalive.C:
			if s.signedOut(r) {
				_ = sse.Redirect("/login")
				return
			}
			if err := sse.PatchSignals([]byte(`{}`)); err != nil {
				return
			}
		case ev := <-ch:
			var err error
			switch ev.Kind {
			case events.Added:
				err = s.pushAdded(r.Context(), sse, f, ev.IDs)
			case events.Updated:
				err = s.pushUpdated(r.Context(), sse, f, ev.IDs)
			case events.Removed:
				err = s.pushRemoved(r.Context(), sse, f, ev.IDs)
			case events.Kept:
				err = s.pushKept(r.Context(), sse, f, ev.IDs)
			case events.Status:
				err = s.pushStatus(sse)
			default:
				err = s.pushRefresh(r.Context(), sse, f)
			}
			if err != nil {
				return
			}
		}
	}
}

func (s *Server) pushStatus(sse *datastar.ServerSentEventGenerator) error {
	if err := sse.PatchElementTempl(views.Problems(s.wrong())); err != nil {
		return err
	}
	return sse.PatchElementTempl(views.StatusPill(s.status(), len(s.wrong()) > 0))
}

func (s *Server) pushRefresh(ctx context.Context, sse *datastar.ServerSentEventGenerator, f store.Filter) error {
	vm, err := s.library(ctx, f)
	if err != nil {
		return err
	}
	if err := sse.PatchElementTempl(views.Library(vm)); err != nil {
		return err
	}
	return s.pushChrome(ctx, sse, vm.Totals, vm.Devices)
}

func (s *Server) pushChrome(ctx context.Context, sse *datastar.ServerSentEventGenerator, t store.Totals, devs []store.Device) error {
	if err := sse.PatchElementTempl(views.Stats(t, s.cfg.Retention, s.cfg.MaxBytes)); err != nil {
		return err
	}
	if err := sse.PatchElementTempl(views.StatusPill(s.status(), len(s.wrong()) > 0)); err != nil {
		return err
	}
	if err := sse.PatchElementTempl(views.DeviceNav(devs)); err != nil {
		return err
	}
	for _, d := range devs {
		if err := sse.PatchElementTempl(views.DeviceHeader(d)); err != nil {
			return err
		}
	}
	return sse.MarshalAndPatchSignals(map[string]any{"ver": s.version.Load()})
}

func (s *Server) pushAdded(ctx context.Context, sse *datastar.ServerSentEventGenerator, f store.Filter, ids []int64) error {
	devs, err := s.store.Devices(ctx, f)
	if err != nil {
		return err
	}
	counts := map[string]int{}
	for _, d := range devs {
		counts[d.Key] = d.Count
	}
	var clips []store.Clip
	for _, id := range ids {
		if c, err := s.store.Get(ctx, id); err == nil && f.Matches(c) {
			clips = append(clips, c)
		}
	}
	slices.SortFunc(clips, func(a, b store.Clip) int { return a.RecordedAt.Compare(b.RecordedAt) })
	var lastDevice string
	shown := 0
	for _, c := range clips {
		// Older footage copied in later doesn't belong at the top.
		top, err := s.store.ClipsByDevice(ctx, f, c.Device, store.Cursor{}, 1)
		if err != nil {
			return err
		}
		if len(top) == 1 && !slices.Contains(ids, top[0].ID) {
			return s.pushRefresh(ctx, sse, f)
		}
		if counts[c.Device] <= 1 {
			return s.pushRefresh(ctx, sse, f) // brand-new camera: rebuild sections
		}
		if err := sse.PatchElementTempl(views.ClipCard(c, true),
			datastar.WithSelectorID("grid-"+c.DeviceSlug()), datastar.WithModePrepend()); err != nil {
			return err
		}
		lastDevice = c.DeviceName()
		shown++
	}
	t, err := s.store.Totals(ctx)
	if err != nil {
		return err
	}
	if err := s.pushChrome(ctx, sse, t, devs); err != nil {
		return err
	}
	if lastDevice != "" {
		msg := "New clip from " + lastDevice
		if shown > 1 {
			msg = strconv.Itoa(shown) + " new clips"
		}
		return sse.PatchElementTempl(views.Toast(msg), datastar.WithSelectorID("toasts"), datastar.WithModeAppend())
	}
	return nil
}

func (s *Server) pushRemoved(ctx context.Context, sse *datastar.ServerSentEventGenerator, f store.Filter, ids []int64) error {
	for _, id := range ids {
		if err := sse.RemoveElementByID("clip-" + strconv.FormatInt(id, 10)); err != nil {
			return err
		}
	}
	devs, err := s.store.Devices(ctx, f)
	if err != nil {
		return err
	}
	// A camera with no clips left drops out of Devices(): remove its now-empty section.
	if err := sse.ExecuteScript(`document.querySelectorAll('[id^="grid-"]').forEach(g => { if (!g.children.length) g.closest('section')?.remove() })`); err != nil {
		return err
	}
	t, err := s.store.Totals(ctx)
	if err != nil {
		return err
	}
	return s.pushChrome(ctx, sse, t, devs)
}

// pushUpdated shows what was found in clips that have just been analysed.
func (s *Server) pushUpdated(ctx context.Context, sse *datastar.ServerSentEventGenerator, f store.Filter, ids []int64) error {
	for _, id := range ids {
		c, err := s.store.Get(ctx, id)
		if err != nil || !f.Matches(c) {
			continue
		}
		if f == store.Everything {
			if err := replaceCard(ctx, sse, c); err != nil {
				return err
			}
			continue
		}
		// In a filtered view the clip is new. Older finds show up on the next load.
		if top, err := s.store.ClipsByDevice(ctx, f, c.Device, store.Cursor{}, 1); err == nil && len(top) == 1 && top[0].ID == id {
			if err := s.pushAdded(ctx, sse, f, []int64{id}); err != nil {
				return err
			}
		}
	}
	return nil
}

// replaceCard redraws a clip's card. Clips further back than the page has loaded have none.
func replaceCard(ctx context.Context, sse *datastar.ServerSentEventGenerator, c store.Clip) error {
	var b strings.Builder
	if err := views.ClipCard(c, false).Render(ctx, &b); err != nil {
		return err
	}
	js, _ := json.Marshal(b.String())
	return sse.ExecuteScript(fmt.Sprintf(`{const c=document.getElementById("clip-%d");if(c){const t=document.createElement("template");t.innerHTML=%s;c.replaceWith(t.content)}}`, c.ID, js))
}

func (s *Server) pushKept(ctx context.Context, sse *datastar.ServerSentEventGenerator, f store.Filter, ids []int64) error {
	for _, id := range ids {
		c, err := s.store.Get(ctx, id)
		if err != nil {
			continue
		}
		if f == store.Kept && !c.Kept {
			if err := s.pushRemoved(ctx, sse, f, []int64{id}); err != nil {
				return err
			}
			continue
		}
		if err := replaceCard(ctx, sse, c); err != nil {
			return err
		}
	}
	return nil
}

// keep marks a clip so that nothing deletes it, or takes the mark away again.
func (s *Server) keep(w http.ResponseWriter, r *http.Request) {
	c, err := s.clip(r)
	if err != nil {
		s.fail(w, err)
		return
	}
	c.Kept = r.URL.Query().Get("on") == "1"
	if err := s.store.SetKept(r.Context(), c.ID, c.Kept); err != nil {
		s.fail(w, err)
		return
	}
	s.broker.Publish(events.Event{Kind: events.Kept, IDs: []int64{c.ID}})
	_ = datastar.NewSSE(w, r).PatchElementTempl(views.KeepButton(c))
}

// more appends the next page of clips for one device.
func (s *Server) more(w http.ResponseWriter, r *http.Request) {
	d, err := s.store.DeviceBySlug(r.Context(), r.PathValue("slug"))
	if err != nil {
		s.fail(w, err)
		return
	}
	at, _ := strconv.ParseInt(r.URL.Query().Get("at"), 10, 64)
	id, _ := strconv.ParseInt(r.URL.Query().Get("id"), 10, 64)
	clips, err := s.store.ClipsByDevice(r.Context(), seenBy(r), d.Key, store.Cursor{At: time.UnixMilli(at), ID: id}, s.cfg.PageSize+1)
	if err != nil {
		s.fail(w, err)
		return
	}
	hasMore := len(clips) > s.cfg.PageSize
	if hasMore {
		clips = clips[:s.cfg.PageSize]
	}
	sse := datastar.NewSSE(w, r)
	for _, c := range clips {
		if err := sse.PatchElementTempl(views.ClipCard(c, false),
			datastar.WithSelectorID("grid-"+d.Slug()), datastar.WithModeAppend()); err != nil {
			return
		}
	}
	var last *store.Clip
	if len(clips) > 0 {
		last = &clips[len(clips)-1]
	}
	_ = sse.PatchElementTempl(views.LoadMore(d.Slug(), last, hasMore))
}

// play loads a clip into the player modal.
func (s *Server) play(w http.ResponseWriter, r *http.Request) {
	c, err := s.clip(r)
	if err != nil {
		s.fail(w, err)
		return
	}
	newer, older, err := s.store.Neighbors(r.Context(), seenBy(r), c)
	if err != nil {
		s.fail(w, err)
		return
	}
	tracks, err := s.store.Tracks(r.Context(), c.ID)
	if err != nil {
		s.fail(w, err)
		return
	}
	sse := datastar.NewSSE(w, r)
	_ = sse.PatchElementTempl(views.PlayerBody(c, newer, older, tracks, s.cfg.Vision))
	_ = sse.MarshalAndPatchSignals(map[string]any{"open": true})
}

// ---------- files ----------

func (s *Server) media(w http.ResponseWriter, r *http.Request) {
	c, err := s.clip(r)
	if err != nil {
		s.fail(w, err)
		return
	}
	f, err := s.store.Open(r.Context(), c)
	if err != nil {
		s.fail(w, err)
		return
	}
	defer f.Close()
	if ct := mime.TypeByExtension(strings.ToLower(filepath.Ext(c.Path))); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	if r.URL.Query().Has("download") {
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": c.Filename}))
	}
	w.Header().Set("Cache-Control", "private, max-age=3600")
	http.ServeContent(w, r, c.Filename, c.ModTime, f) // handles Range requests for seeking
}

func (s *Server) thumb(w http.ResponseWriter, r *http.Request) {
	c, err := s.clip(r)
	if err != nil || c.Thumb == "" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Cache-Control", "private, max-age=86400")
	if c.Thumb != store.InDatabase {
		http.ServeFile(w, r, c.Thumb)
		return
	}
	b, err := s.store.Thumb(r.Context(), c.ID)
	if err != nil {
		w.Header().Del("Cache-Control")
		s.fail(w, err)
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	_, _ = w.Write(b)
}

// tracks gives the player the boxes to draw.
func (s *Server) tracks(w http.ResponseWriter, r *http.Request) {
	c, err := s.clip(r)
	if err != nil {
		s.fail(w, err)
		return
	}
	list, err := s.store.Tracks(r.Context(), c.ID)
	if err != nil {
		s.fail(w, err)
		return
	}
	type track struct {
		Kind   string          `json:"kind"`
		Label  string          `json:"label"`
		Points json.RawMessage `json:"points"`
	}
	out := []track{}
	for i, t := range list {
		out = append(out, track{string(t.Kind), views.TrackName(list, i), t.Points})
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) face(w http.ResponseWriter, r *http.Request) {
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	b, err := s.store.Face(r.Context(), id)
	if err != nil {
		s.fail(w, err)
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "no-store") // gone from here means gone
	_, _ = w.Write(b)
}

func (s *Server) clip(r *http.Request) (store.Clip, error) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		return store.Clip{}, store.ErrNotFound
	}
	return s.store.Get(r.Context(), id)
}

// ---------- webhook ----------

type purgeRequest struct {
	OlderThanDays  *float64 `json:"older_than_days"`
	OlderThanHours *float64 `json:"older_than_hours"`
	DryRun         bool     `json:"dry_run"`
}

// purgeHook deletes old clips. Auth: "Authorization: Bearer <CLIPVAULT_WEBHOOK_TOKEN>".
// Body (all optional): {"older_than_days": 14, "dry_run": true}
func (s *Server) purgeHook(w http.ResponseWriter, r *http.Request) {
	if s.cfg.WebhookToken == "" {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "webhook disabled: set CLIPVAULT_WEBHOOK_TOKEN"})
		return
	}
	got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	if subtle.ConstantTimeCompare([]byte(got), []byte(s.cfg.WebhookToken)) != 1 {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return
	}
	var req purgeRequest
	body, _ := io.ReadAll(io.LimitReader(r.Body, 4096))
	if len(strings.TrimSpace(string(body))) > 0 {
		if err := json.Unmarshal(body, &req); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON: " + err.Error()})
			return
		}
	}
	age := s.cfg.Retention
	switch {
	case req.OlderThanDays != nil:
		age = time.Duration(*req.OlderThanDays * float64(24*time.Hour))
	case req.OlderThanHours != nil:
		age = time.Duration(*req.OlderThanHours * float64(time.Hour))
	}
	res, err := s.purger.Run(r.Context(), age, req.DryRun)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// ---------- helpers ----------

func (s *Server) fail(w http.ResponseWriter, err error) {
	if errors.Is(err, store.ErrNotFound) || errors.Is(err, fs.ErrNotExist) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	s.log.Error("request failed", "err", err)
	http.Error(w, "internal error", http.StatusInternalServerError)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func cacheFor(d time.Duration, h http.Handler) http.Handler {
	v := "public, max-age=" + strconv.Itoa(int(d.Seconds()))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", v)
		h.ServeHTTP(w, r)
	})
}

func logRequests(log *slog.Logger, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		h.ServeHTTP(w, r)
		if !strings.HasPrefix(r.URL.Path, "/assets/") && !strings.HasPrefix(r.URL.Path, "/thumbs/") && r.URL.Path != "/sse/live" {
			log.Debug("http", "method", r.Method, "path", r.URL.Path, "took", time.Since(start).Round(time.Microsecond))
		}
	})
}
