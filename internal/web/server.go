// Package web serves the clip browser UI, media files and the purge webhook.
package web

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/hex"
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

func init() {
	h := sha256.New()
	for _, p := range []string{"css/app.css", "js/app.js", "js/theme.js", "js/datastar.js"} {
		b, err := assets.ReadFile("assets/" + p)
		if err != nil {
			panic(err) // they are part of the program
		}
		h.Write(b)
	}
	views.AssetVersion = hex.EncodeToString(h.Sum(nil)[:6])
}

type Server struct {
	Live   Live   // nil when Nest isn't set up; set it before serving
	Google Google // fetches Google's clips; may be nil, and is set before serving too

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
			if ev.Kind != events.Status && ev.Kind != events.Watched && ev.Kind != events.Fetching {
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
	mux.HandleFunc("GET /clips/{id}/timeline", s.timeline)
	mux.HandleFunc("GET /media/{id}", s.media)
	mux.HandleFunc("GET /thumbs/{id}", s.thumb)
	mux.HandleFunc("GET /clips/{id}/tracks", s.tracks)
	mux.HandleFunc("GET /faces/{id}", s.picture(s.store.Face))
	mux.HandleFunc("GET /sightings/{id}", s.picture(s.store.Picture))
	mux.HandleFunc("POST /clips/{id}/watched", s.watched)
	mux.HandleFunc("POST /clips/watched", s.allWatched)
	mux.HandleFunc("POST /clips/{id}/keep", s.admin(s.keep))
	mux.HandleFunc("POST /clips/{id}/delete", s.admin(s.remove))
	mux.HandleFunc("POST /clips/delete", s.admin(s.removePicked))
	mux.HandleFunc("GET /schedule", s.admin(s.schedulePage))
	mux.HandleFunc("POST /schedule", s.admin(s.saveSchedule))
	mux.HandleFunc("POST /schedule/run", s.admin(s.cleanNow))
	mux.HandleFunc("POST /google/every", s.admin(s.saveInterval))
	mux.HandleFunc("POST /google/fetch", s.admin(s.fetchNow))
	mux.HandleFunc("POST /recording", s.admin(s.recording))
	mux.HandleFunc("POST /live/{camera}/start", s.liveCall(s.liveStart))
	mux.HandleFunc("POST /live/{camera}/extend", s.liveCall(s.liveExtend))
	mux.HandleFunc("POST /live/{camera}/stop", s.liveCall(s.liveStop))
	mux.HandleFunc("GET /users", s.accounts(s.usersPage))
	mux.HandleFunc("POST /users/password", s.accounts(s.ownPassword))
	mux.HandleFunc("POST /users/add", s.accounts(s.admin(s.addUser)))
	mux.HandleFunc("POST /users/remove", s.accounts(s.admin(s.removeUser)))
	mux.HandleFunc("POST /users/reset", s.accounts(s.admin(s.resetPassword)))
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
	vm.Layout = layoutOf(r)
	vm.Camera = "all"
	for _, d := range vm.Devices {
		if d.Slug() == q.Get("cam") {
			vm.Camera = d.Slug()
		}
	}
	vm.Version = s.version.Load()
	vm.Status = s.status()
	vm.Live = s.liveCameras()
	vm.Google = s.google(r.Context())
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

// devices lists the cameras that have clips, then those that have none yet: a camera that has
// recorded nothing should look quiet, not missing.
func (s *Server) devices(ctx context.Context, f store.Filter) ([]store.Device, error) {
	devs, err := s.store.Devices(ctx, f)
	if err != nil {
		return nil, err
	}
	news, err := s.store.News(ctx, s.user(ctx).Name, f)
	if err != nil {
		return nil, err
	}
	for _, n := range news {
		if i := slices.IndexFunc(devs, func(d store.Device) bool { return d.Key == n.Device }); i >= 0 {
			devs[i].New = n.Count
		}
	}
	if f != store.Everything {
		return devs, nil
	}
	for _, c := range s.liveCameras() {
		if !slices.ContainsFunc(devs, func(d store.Device) bool { return d.Key == c.Key }) {
			devs = append(devs, store.Device{Key: c.Key})
		}
	}
	return devs, nil
}

// cards adds what the clips' cards say: whether this user has watched them and what was spotted.
func (s *Server) cards(ctx context.Context, clips []store.Clip) ([]views.Card, error) {
	about, err := s.store.About(ctx, s.user(ctx).Name, clips)
	if err != nil {
		return nil, err
	}
	out := make([]views.Card, len(clips))
	for i, c := range clips {
		out[i] = views.Card{Clip: c, About: about[c.ID], Vision: s.cfg.Vision}
	}
	return out, nil
}

// maxSightings is how many pictures a filter shows.
const maxSightings = 120

func (s *Server) library(ctx context.Context, f store.Filter) (views.LibraryVM, error) {
	vm := views.LibraryVM{Seen: f, Vision: s.cfg.Vision, User: s.user(ctx).Name, Admin: s.user(ctx).Admin}
	var err error
	if vm.Plan, err = s.plan(ctx); err != nil {
		return vm, err
	}
	if vm.Totals, err = s.store.Totals(ctx); err != nil {
		return vm, err
	}
	if vm.News, err = s.store.News(ctx, vm.User, store.Everything); err != nil {
		return vm, err
	}
	if vm.Devices, err = s.devices(ctx, f); err != nil {
		return vm, err
	}
	if vm.Sightings, err = s.store.Sightings(ctx, f, maxSightings); err != nil {
		return vm, err
	}
	for _, d := range vm.Devices {
		if d.Count == 0 {
			vm.Sections = append(vm.Sections, views.Section{Device: d})
			continue
		}
		clips, err := s.store.ClipsByDevice(ctx, f, d.Key, store.Cursor{}, s.cfg.PageSize)
		if err != nil {
			return vm, err
		}
		cards, err := s.cards(ctx, clips)
		if err != nil {
			return vm, err
		}
		vm.Sections = append(vm.Sections, views.Section{Device: d, Clips: cards, HasMore: d.Count > len(clips)})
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
	if err := s.pushStatus(r.Context(), sse); err != nil {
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
			case events.Watched:
				err = s.pushWatched(r.Context(), sse, f, ev)
			case events.Fetching:
				err = s.pushFetch(r.Context(), sse)
			case events.Status:
				err = s.pushStatus(r.Context(), sse)
			default:
				err = s.pushRefresh(r.Context(), sse, f)
			}
			if err != nil {
				return
			}
		}
	}
}

func (s *Server) pushStatus(ctx context.Context, sse *datastar.ServerSentEventGenerator) error {
	if err := sse.PatchElementTempl(views.Problems(s.wrong())); err != nil {
		return err
	}
	if err := sse.PatchElementTempl(views.LiveBar(s.liveCameras())); err != nil {
		return err
	}
	if err := sse.PatchElementTempl(views.RecordSwitch(s.status(), s.user(ctx).Admin)); err != nil {
		return err
	}
	if err := s.pushFetch(ctx, sse); err != nil {
		return err
	}
	return sse.PatchElementTempl(views.StatusPill(s.status(), len(s.wrong()) > 0))
}

func (s *Server) pushFetch(ctx context.Context, sse *datastar.ServerSentEventGenerator) error {
	g, admin := s.google(ctx), s.user(ctx).Admin
	if err := sse.PatchElementTempl(views.FetchButton(g, admin)); err != nil {
		return err
	}
	if err := sse.PatchElementTempl(views.FetchProgress(g, admin)); err != nil {
		return err
	}
	return sse.PatchElementTempl(views.FetchResult(g, admin))
}

func (s *Server) pushRefresh(ctx context.Context, sse *datastar.ServerSentEventGenerator, f store.Filter) error {
	vm, err := s.library(ctx, f)
	if err != nil {
		return err
	}
	if err := sse.PatchElementTempl(views.Library(vm)); err != nil {
		return err
	}
	if err := sse.PatchElementTempl(views.Sightings(f, vm.Sightings, len(vm.Sections) > 0)); err != nil {
		return err
	}
	return s.pushChrome(ctx, sse, f, vm.Totals, vm.Devices)
}

func (s *Server) pushSightings(ctx context.Context, sse *datastar.ServerSentEventGenerator, f store.Filter) error {
	list, err := s.store.Sightings(ctx, f, maxSightings)
	if err != nil {
		return err
	}
	return sse.PatchElementTempl(views.Sightings(f, list, true))
}

func (s *Server) pushChrome(ctx context.Context, sse *datastar.ServerSentEventGenerator, f store.Filter, t store.Totals, devs []store.Device) error {
	p, err := s.plan(ctx)
	if err != nil {
		return err
	}
	if err := sse.PatchElementTempl(views.Stats(t, p)); err != nil {
		return err
	}
	news, err := s.store.News(ctx, s.user(ctx).Name, store.Everything)
	if err != nil {
		return err
	}
	if err := sse.PatchElementTempl(views.WhatsNew(f, news, s.cfg.Vision)); err != nil {
		return err
	}
	if err := sse.PatchElementTempl(views.StillNote(f, t.Still)); err != nil {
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
	devs, err := s.devices(ctx, f)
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
		card, err := s.cards(ctx, []store.Clip{c})
		if err != nil {
			return err
		}
		if err := sse.PatchElementTempl(views.ClipCard(card[0], true),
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
	if err := s.pushChrome(ctx, sse, f, t, devs); err != nil {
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
		if err := sse.RemoveElementf("#clip-%d, #moment-%d", id, id); err != nil {
			return err
		}
	}
	devs, err := s.devices(ctx, f)
	if err != nil {
		return err
	}
	if len(devs) == 0 {
		return s.pushRefresh(ctx, sse, f) // says that there is nothing left
	}
	if err := s.pushSightings(ctx, sse, f); err != nil {
		return err
	}
	for _, d := range devs {
		if d.Count == 0 {
			if err := sse.PatchElementTempl(views.DeviceSection(views.Section{Device: d})); err != nil {
				return err
			}
		}
	}
	// An emptied section loads its older clips, or goes if the camera has none left.
	if err := sse.ExecuteScript(`document.querySelectorAll('[id^="grid-"]').forEach(g => { if (g.children.length) return; const s = g.closest('section'), more = s?.querySelector('[id^="more-"] button'); if (more) more.click(); else s?.remove() })`); err != nil {
		return err
	}
	t, err := s.store.Totals(ctx)
	if err != nil {
		return err
	}
	return s.pushChrome(ctx, sse, f, t, devs)
}

// pushUpdated shows what was found in clips that have just been analysed.
func (s *Server) pushUpdated(ctx context.Context, sse *datastar.ServerSentEventGenerator, f store.Filter, ids []int64) error {
	if f.Finds() {
		if devs, err := s.devices(ctx, f); err != nil {
			return err
		} else if len(devs) > 0 {
			if err := s.pushSightings(ctx, sse, f); err != nil {
				return err
			}
		}
	}
	for _, id := range ids {
		c, err := s.store.Get(ctx, id)
		if err != nil {
			continue
		}
		if err := s.pushFound(ctx, sse, c); err != nil {
			return err
		}
		if !f.Matches(c) {
			if f == store.Everything || f == store.Still { // it turned out to belong on the other page
				if err := s.pushRemoved(ctx, sse, f, []int64{id}); err != nil {
					return err
				}
			}
			continue
		}
		if f == store.Everything || f == store.Google { // it is there already
			if err := s.replaceCard(ctx, sse, c); err != nil {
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
	return s.pushCounts(ctx, sse, f) // what is new may have a name now
}

// drawBoxes makes the player fetch the boxes of the clip it has open.
const drawBoxes = `document.dispatchEvent(new Event("boxes"))`

// openBoxes does the same for a clip that was just opened, and goes to the first thing in it.
const openBoxes = `document.dispatchEvent(new CustomEvent("boxes", {detail: "opened"}))`

// pushFound adds what was found to the player, if it has this clip open.
func (s *Server) pushFound(ctx context.Context, sse *datastar.ServerSentEventGenerator, c store.Clip) error {
	tracks, err := s.store.Tracks(ctx, c.ID)
	if err != nil {
		return err
	}
	var b strings.Builder
	if err := views.PlayerFound(c, tracks, s.cfg.Vision).Render(ctx, &b); err != nil {
		return err
	}
	js, _ := json.Marshal(b.String())
	return sse.ExecuteScript(fmt.Sprintf(`if(document.getElementById("player-video")?.dataset.clip==="%d"){const t=document.createElement("template");t.innerHTML=%s;document.getElementById("player-found")?.replaceWith(t.content);%s}`, c.ID, js, drawBoxes))
}

// replaceCard redraws a clip's card. Clips further back than the page has loaded have none.
func (s *Server) replaceCard(ctx context.Context, sse *datastar.ServerSentEventGenerator, c store.Clip) error {
	card, err := s.cards(ctx, []store.Clip{c})
	if err != nil {
		return err
	}
	var b strings.Builder
	if err := views.ClipCard(card[0], false).Render(ctx, &b); err != nil {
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
		if len(f.Picks()) == 0 && !f.Matches(c) {
			if err := s.pushRemoved(ctx, sse, f, []int64{id}); err != nil {
				return err
			}
			continue
		}
		if err := s.replaceCard(ctx, sse, c); err != nil {
			return err
		}
	}
	return nil
}

// pushWatched takes the marks for new clips away, on every page this user has open.
func (s *Server) pushWatched(ctx context.Context, sse *datastar.ServerSentEventGenerator, f store.Filter, ev events.Event) error {
	if ev.User != s.user(ctx).Name { // nothing to see here, but the page is still up to date
		return sse.MarshalAndPatchSignals(map[string]any{"ver": s.version.Load()})
	}
	if len(ev.IDs) == 0 {
		return s.pushRefresh(ctx, sse, f)
	}
	for _, id := range ev.IDs {
		if c, err := s.store.Get(ctx, id); err == nil {
			if err := s.replaceCard(ctx, sse, c); err != nil {
				return err
			}
		}
	}
	return s.pushCounts(ctx, sse, f)
}

// pushCounts redraws everything around the clips.
func (s *Server) pushCounts(ctx context.Context, sse *datastar.ServerSentEventGenerator, f store.Filter) error {
	devs, err := s.devices(ctx, f)
	if err != nil {
		return err
	}
	t, err := s.store.Totals(ctx)
	if err != nil {
		return err
	}
	return s.pushChrome(ctx, sse, f, t, devs)
}

// watched is called by the player once a new clip plays.
func (s *Server) watched(w http.ResponseWriter, r *http.Request) {
	c, err := s.clip(r)
	if err != nil {
		s.fail(w, err)
		return
	}
	user := s.user(r.Context()).Name
	first, err := s.store.SetWatched(r.Context(), user, c.ID)
	if err != nil {
		s.fail(w, err)
		return
	}
	if first {
		s.version.Add(1) // here and not in TrackVersion, so that the pages told about it know the new one
		s.broker.Publish(events.Event{Kind: events.Watched, IDs: []int64{c.ID}, User: user})
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) allWatched(w http.ResponseWriter, r *http.Request) {
	user := s.user(r.Context()).Name
	if err := s.store.SetAllWatched(r.Context(), user); err != nil {
		s.fail(w, err)
		return
	}
	s.version.Add(1)
	s.broker.Publish(events.Event{Kind: events.Watched, User: user})
	w.WriteHeader(http.StatusNoContent)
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
	sse := datastar.NewSSE(w, r)
	_ = sse.PatchElementTempl(views.KeepButton(c))
	_ = sse.PatchElementTempl(views.DeleteButton(c))
	_ = sse.MarshalAndPatchSignals(map[string]any{"sure": false})
}

// remove deletes the clip in the player for good. Open pages drop its card through the broker.
func (s *Server) remove(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		s.fail(w, store.ErrNotFound)
		return
	}
	err = s.purger.Delete(r.Context(), id)
	sse := datastar.NewSSE(w, r)
	if err != nil {
		s.log.Warn("deleting a clip", "id", id, "err", err)
		_ = sse.MarshalAndPatchSignals(map[string]any{"sure": false})
		_ = sse.PatchElementTempl(views.Toast("Not deleted: "+err.Error()), datastar.WithSelectorID("toasts"), datastar.WithModeAppend())
		return
	}
	_ = sse.PatchElementTempl(views.PlayerEmpty()) // also stops the video
	_ = sse.MarshalAndPatchSignals(map[string]any{"open": false, "sure": false})
	_ = sse.PatchElementTempl(views.Toast("Clip deleted"), datastar.WithSelectorID("toasts"), datastar.WithModeAppend())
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
	cards, err := s.cards(r.Context(), clips)
	if err != nil {
		s.log.Warn("older clips", "err", err)
		return
	}
	for _, c := range cards {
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
	about, err := s.store.About(r.Context(), s.user(r.Context()).Name, []store.Clip{c})
	if err != nil {
		s.fail(w, err)
		return
	}
	sse := datastar.NewSSE(w, r)
	_ = sse.PatchElementTempl(views.PlayerBody(c, newer, older, tracks, s.cfg.Vision, s.user(r.Context()).Admin, about[c.ID].New))
	_ = sse.MarshalAndPatchSignals(map[string]any{"open": true, "sure": false, "allTracks": false})
	_ = sse.ExecuteScript(startAt(seenBy(r), tracks) + openBoxes)
}

// timelinePage is how many clips the timeline gets at a time, on each side.
const timelinePage = 40

// timeline lists the clips the same camera made around one: on both sides of it and itself,
// or with ?side=newer or ?side=older only those beyond it. Newest first.
func (s *Server) timeline(w http.ResponseWriter, r *http.Request) {
	c, err := s.clip(r)
	if err != nil {
		s.fail(w, err)
		return
	}
	ctx, f, side := r.Context(), seenBy(r), r.URL.Query().Get("side")
	var clips []store.Clip
	var moreNewer, moreOlder bool
	if side != "older" {
		if clips, err = s.store.Newer(ctx, f, c, timelinePage+1); err != nil {
			s.fail(w, err)
			return
		}
		if moreNewer = len(clips) > timelinePage; moreNewer {
			clips = clips[:timelinePage]
		}
		slices.Reverse(clips)
	}
	if side == "" {
		clips = append(clips, c)
	}
	if side != "newer" {
		older, err := s.store.ClipsByDevice(ctx, f, c.Device, store.Cursor{At: c.RecordedAt, ID: c.ID}, timelinePage+1)
		if err != nil {
			s.fail(w, err)
			return
		}
		if moreOlder = len(older) > timelinePage; moreOlder {
			older = older[:timelinePage]
		}
		clips = append(clips, older...)
	}
	cards, err := s.cards(ctx, clips)
	if err != nil {
		s.fail(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if err := views.Moments(cards, moreNewer, moreOlder).Render(ctx, w); err != nil {
		s.log.Warn("timeline", "err", err)
	}
}

// startAt makes the player open a clip at the picture it was picked by, if any.
func startAt(f store.Filter, tracks []store.Track) string {
	from := ""
	for _, t := range tracks {
		if slices.Contains(f.Picks(), t.ID) {
			at := t.Start
			if f.Base() == store.Faces {
				at = t.FaceAt
			}
			from = strconv.FormatFloat(at.Seconds(), 'f', 2, 64)
			break
		}
	}
	return `document.getElementById("player-video").dataset.from="` + from + `";`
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

// picture serves what was cut out of a clip: faces, or whole people and things.
func (s *Server) picture(get func(context.Context, int64) ([]byte, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
		b, err := get(r.Context(), id)
		if err != nil {
			s.fail(w, err)
			return
		}
		w.Header().Set("Content-Type", "image/jpeg")
		w.Header().Set("Cache-Control", "no-store") // gone from here means gone
		_, _ = w.Write(b)
	}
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
