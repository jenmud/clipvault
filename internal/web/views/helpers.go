package views

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/a-h/templ"

	"clipvault/internal/ghome"
	"clipvault/internal/health"
	"clipvault/internal/recorder"
	"clipvault/internal/schedule"
	"clipvault/internal/store"
	"clipvault/internal/vision"
)

// AssetVersion changes with the scripts and styles, so that browsers don't use old ones after an update.
var AssetVersion string

type themeKey struct{}

// WithTheme makes the pages light instead of dark, which is the default.
func WithTheme(ctx context.Context, light bool) context.Context {
	return context.WithValue(ctx, themeKey{}, light)
}

func theme(ctx context.Context) string {
	if light, _ := ctx.Value(themeKey{}).(bool); light {
		return "light"
	}
	return "dark"
}

func asset(path string) string { return "/assets/" + path + "?v=" + AssetVersion }

// Card is a clip as it appears on the page.
type Card struct {
	store.Clip
	store.About
	Vision bool // clips are being searched
}

type Section struct {
	Device  store.Device
	Clips   []Card
	HasMore bool
}

type LibraryVM struct {
	Totals    store.Totals
	News      []store.News // what the user has not watched yet
	Devices   []store.Device
	Sections  []Section
	Version   int64
	Status    recorder.Status
	Seen      store.Filter     // only clips with these in them
	Sightings []store.Sighting // pictures to pick clips by
	Vision    bool             // clips are being analysed
	Camera    string           // camera picked when the page loads
	Problems  []health.Problem
	Live      []recorder.LiveCamera
	Google    ghome.State   // fetching the clips Google recorded
	Plan      schedule.Plan // when clips are deleted
	Layout    string        // how the clips are laid out, one of Layouts
	User      string        // who is signed in, "" when sign-in is off
	Admin     bool
}

func filterName(f store.Filter) string {
	switch f {
	case store.Everything:
		return "All activity"
	case store.Still:
		return "No movement"
	case store.Google:
		return "From Google"
	}
	return strings.ToUpper(string(f[:1])) + string(f[1:])
}

// filters leaves out the ones that need clips to be searched.
func filters(vision bool) []store.Filter {
	if vision {
		return store.Filters
	}
	return []store.Filter{store.Everything, store.Kept, store.Google}
}

func keepAction(c store.Clip) string {
	on := "1"
	if c.Kept {
		on = "0"
	}
	return "@post('/clips/" + id(c.ID) + "/keep?on=" + on + "')"
}

func fetchStep(p ghome.Progress) string {
	switch {
	case p.Camera == "":
		return "Asking Google for your cameras"
	case !p.Download:
		return fmt.Sprintf("Checking %s (%d of %d)", p.Camera, p.Step, p.Of)
	}
	return fmt.Sprintf("Clip %d of %d · %s", p.Step, p.Of, p.Camera) // short, for phones
}

func fetchBytes(p ghome.Progress) string {
	switch {
	case !p.Download || p.Got == 0:
		return ""
	case p.Size > 0:
		return HumanBytes(p.Got) + " of " + HumanBytes(p.Size)
	}
	return HumanBytes(p.Got)
}

// A bar without a value is one that moves without saying how far it is.
func valueNow(share float64) templ.Attributes {
	if share < 0 {
		return nil
	}
	return templ.Attributes{"aria-valuenow": strconv.Itoa(int(share * 100))}
}

func barWidth(share float64) string {
	if share < 0 {
		return "width: 35%"
	}
	return fmt.Sprintf("width: %.1f%%", max(share*100, 2)) // enough to be seen
}

func every(minutes int) string {
	if minutes == 60 {
		return "1 hour"
	}
	return plural(minutes, "minute")
}

func recordAction(on bool) string {
	if on {
		return "@post('/recording?on=0')"
	}
	return "@post('/recording?on=1')"
}

func deleteAction(c store.Clip) string { return "@post('/clips/" + id(c.ID) + "/delete')" }

func storageHint(p schedule.Plan) string {
	switch {
	case p.MaxBytes > 0:
		return "of " + HumanBytes(p.MaxBytes)
	case p.On:
		return "kept for " + plural(p.Days, "day")
	}
	return "kept until you delete them"
}

// Layout is a way to show the clips. The styles do the rest.
type Layout struct{ Key, Name string }

var Layouts = []Layout{{"large", "Large thumbnails"}, {"medium", "Medium thumbnails"}, {"small", "Small thumbnails"}, {"list", "List"}}

// ScheduleVM is the page on which admins say when clips are deleted.
type ScheduleVM struct {
	Google        ghome.State
	User          store.User
	Now           time.Time
	Plan          schedule.Plan
	Last          schedule.Run
	Totals        store.Totals
	Would, Kept   int // clips that are old enough now, and those of them that stay
	WouldFree     int64
	CantTell      string // why that isn't known
	Done, Problem string
	Sure          string // the size limit that has to be confirmed
}

// weekdays start on Monday.
var weekdays = []time.Weekday{time.Monday, time.Tuesday, time.Wednesday, time.Thursday, time.Friday, time.Saturday, time.Sunday}

func planTime(p schedule.Plan) string { return fmt.Sprintf("%02d:%02d", p.Minute/60, p.Minute%60) }

func gigabytes(n int64) string {
	if n == 0 {
		return ""
	}
	return strconv.FormatFloat(math.Round(float64(n)/(1<<30)*100)/100, 'f', -1, 64)
}

func nextRun(vm ScheduleVM) string {
	t := vm.Plan.Next(vm.Now)
	if t.IsZero() {
		return "Not scheduled"
	}
	return moment(t)
}

func lastRun(r schedule.Run) string {
	if r.At.IsZero() {
		return "None yet"
	}
	s := fmt.Sprintf("%s: %s deleted, %s freed", moment(r.At), plural(r.Deleted, "clip"), HumanBytes(r.Freed))
	if r.Failed > 0 {
		s += ". Some couldn't be deleted; the log says why."
	}
	return s
}

func oldEnough(vm ScheduleVM) string {
	if vm.CantTell != "" {
		return "Can't tell: " + vm.CantTell
	}
	s := plural(vm.Would, "clip") + ", " + HumanBytes(vm.WouldFree)
	if vm.Kept > 0 {
		s += ", and " + strconv.Itoa(vm.Kept) + " kept"
	}
	return s
}

func moment(t time.Time) string { return t.Format("Monday 2 January, 3:04 PM") }

func filterAction(f store.Filter) string {
	return "location.href = '/?seen=" + string(f) + "&cam=' + $device"
}

// filterChosen is the same for the menu on phones.
const filterChosen = "location.href = '/?seen=' + el.value + '&cam=' + $device"

// sightingsFirst is how many pictures a phone shows before asking for the rest: two rows. The
// styles have the same number.
const sightingsFirst = 8

// tracksFirst is the same for what was found in the clip in the player.
const tracksFirst = 6

// togglePick picks one more picture, or takes it out again.
func togglePick(f store.Filter, id int64) string {
	p := f.Picks()
	if i := slices.Index(p, id); i >= 0 {
		return filterAction(f.Pick(slices.Delete(p, i, i+1)...))
	}
	return filterAction(f.Pick(append(p, id)...))
}

func isPicked(f store.Filter, id int64) bool { return slices.Contains(f.Picks(), id) }

func sightingURL(f store.Filter, g store.Sighting) string {
	if f.Base() == store.Faces {
		return "/faces/" + id(g.ID)
	}
	return "/sightings/" + id(g.ID)
}

func sightingName(f store.Filter, g store.Sighting) string {
	what := g.Label
	if f.Base() == store.Faces {
		what = "face"
	}
	return strings.ToUpper(what[:1]) + what[1:] + ", " + store.Device{Key: g.Device}.Name() + ", " + dayLabel(g.At) + " " + timeOfDay(g.At)
}

// Tag is a word on a clip's card. Kind gives it the colour that the player uses for it as well.
type Tag struct{ Kind, Text string }

// found says what was spotted in a clip. Until it has been searched, that is only what the camera
// reported.
func found(c Card) (out []Tag) {
	t := c.Trigger()
	if !c.Seen.Done() {
		if t == "google" {
			out = append(out, Tag{Text: "From Google"})
		} else if t != "" {
			out = append(out, Tag{Text: capital(t)})
		}
		if c.Vision && c.Seen.Waiting() {
			out = append(out, Tag{Text: searching})
		}
		return out
	}
	if t == "google" {
		out = append(out, Tag{Text: "From Google"})
	} else if t == "doorbell" || t == "manual" {
		out = append(out, Tag{Text: capital(t)})
	}
	for _, s := range c.Spots {
		text := capital(s.Label)
		if s.Kind == vision.Person && c.Seen.People > 1 {
			text = strconv.Itoa(c.Seen.People) + " people"
		}
		if s.Kind == vision.Motion && len(c.Spots) > 1 {
			continue // the others say more
		}
		out = append(out, Tag{string(s.Kind), text})
	}
	if len(c.Spots) == 0 {
		if t == "sound" {
			out = append(out, Tag{Text: capital(t)})
		} else if t == "person" { // they left before the clip began
			out = append(out, Tag{Text: "Google: person"})
		} else if t != "manual" && t != "doorbell" && t != "google" {
			out = append(out, Tag{Text: "No movement"})
		}
	}
	return out
}

func capital(s string) string {
	if s == "" {
		return ""
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// cardName is what a screen reader says for a card.
func cardName(c Card) string {
	s := "Play "
	if c.New {
		s += "new "
	}
	s += c.DeviceName() + " clip, " + dayLabel(c.RecordedAt) + " at " + timeOfDay(c.RecordedAt)
	for _, t := range found(c) {
		s += ", " + t.Text
	}
	return s
}

// searching stands in for what is in a clip until that is known. The timeline leaves it out.
const searching = "Searching…"

// momentColour is the colour of a clip on the timeline: of the first thing spotted in it.
func momentColour(c Card) string {
	for _, f := range found(c) {
		if f.Kind != "" {
			return "track-" + f.Kind
		}
	}
	return ""
}

// wallClock is the time on the clock where the server is, in milliseconds as if that were UTC.
// The browser may be in another time zone and should show the same times as the page.
func wallClock(t time.Time) int64 {
	_, off := t.Zone()
	return t.UnixMilli() + int64(off)*1000
}

// newsCount is how many clips someone has yet to watch.
func newsCount(news []store.News) (n int) {
	for _, d := range news {
		n += d.Count
	}
	return n
}

func newsSpots(n store.News, searching bool) string {
	var out []string
	for _, s := range n.Spots {
		if s.Kind != vision.Motion || len(n.Spots) == 1 {
			out = append(out, capital(s.Label))
		}
	}
	if searching && n.Waiting > 0 {
		out = append(out, strconv.Itoa(n.Waiting)+" still being searched")
	}
	return strings.Join(out, ", ")
}

// newsAction shows a camera's clips. A page that shows only some clips might leave the new ones out.
func newsAction(f store.Filter, slug string) string {
	if f != store.Everything {
		return "location.href = '/?cam=" + slug + "'"
	}
	return "$device = '" + slug + "'; document.getElementById('clips').scrollIntoView({behavior: 'smooth'})"
}

func watchedAction(c store.Clip) string { return "@post('/clips/" + id(c.ID) + "/watched')" }

// TrackName tells several of a kind apart: "Person 1", "Person 2", "Dog".
func TrackName(all []store.Track, i int) string {
	n, of := 0, 0
	for j, t := range all {
		if t.Label == all[i].Label {
			of++
			if j <= i {
				n++
			}
		}
	}
	name := strings.ToUpper(all[i].Label[:1]) + all[i].Label[1:]
	if of > 1 {
		name += " " + strconv.Itoa(n)
	}
	return name
}

func at(d time.Duration) string {
	s := int(d.Seconds())
	return fmt.Sprintf("%d:%02d", s/60, s%60)
}

// seekTo jumps to a little before the moment, so it isn't missed.
func seekTo(d time.Duration) string {
	return fmt.Sprintf("{const v = document.getElementById('player-video'); v.currentTime = %.2f; v.play()}", max(d.Seconds()-0.5, 0))
}

// markPlace puts a track on the strip that stands for the whole clip.
func markPlace(t store.Track, length time.Duration) string {
	from := min(t.Start.Seconds()/length.Seconds(), 1) * 100
	to := min(t.End.Seconds()/length.Seconds(), 1) * 100
	return fmt.Sprintf("left: %.2f%%; width: max(%.2f%%, 6px)", min(from, 99), max(to-from, 0))
}

func trackStart(t store.Track) time.Duration {
	if t.HasFace {
		return t.FaceAt
	}
	return t.Start
}

func (s Section) Last() *store.Clip {
	if len(s.Clips) == 0 {
		return nil
	}
	return &s.Clips[len(s.Clips)-1].Clip
}

// Browsers keep videos and pictures for a while. The time in the address makes sure that a file
// is never shown for another one.
func mediaURL(c store.Clip) string { return "/media/" + id(c.ID) + "?v=" + id(c.ModTime.UnixMilli()) }
func thumbURL(c store.Clip) string { return "/thumbs/" + id(c.ID) + "?v=" + id(c.ModTime.UnixMilli()) }

// poster is what the player shows until the video starts. Phones may wait for a tap.
func poster(c store.Clip) string {
	if c.Thumb == "" {
		return ""
	}
	return thumbURL(c)
}

func id(n int64) string { return strconv.FormatInt(n, 10) }

func playAction(c store.Clip) string {
	return "$open = true; @get('/clips/" + id(c.ID) + "/play')"
}

func moreAction(slug string, last *store.Clip) string {
	return fmt.Sprintf("@get('/devices/%s/more?at=%d&id=%d')", slug, last.RecordedAt.UnixMilli(), last.ID)
}

func showFor(slug string) string {
	return "$device == 'all' || $device == '" + slug + "'"
}

func pick(slug string) string {
	return "$device = '" + slug + "'; window.scrollTo({top: 0, behavior: 'smooth'})"
}

func isActive(slug string) string { return "$device == '" + slug + "'" }

func signals(vm LibraryVM) string {
	return fmt.Sprintf("{device: '%s', open: false, sure: false, allSeen: %t, allTracks: false, ver: %d, seen: '%s'}", vm.Camera, len(vm.Seen.Picks()) > 0, vm.Version, vm.Seen)
}

func HumanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "KMGTPE"[exp])
}

func clock(d time.Duration) string {
	if d <= 0 {
		return ""
	}
	d = d.Round(time.Second)
	h, m, s := int(d.Hours()), int(d.Minutes())%60, int(d.Seconds())%60
	if h > 0 {
		return fmt.Sprintf("%d:%02d:%02d", h, m, s)
	}
	return fmt.Sprintf("%d:%02d", m, s)
}

func timeOfDay(t time.Time) string { return t.Format("3:04:05 PM") }

func dayLabel(t time.Time) string {
	now := time.Now()
	y1, m1, d1 := now.Date()
	y2, m2, d2 := t.Date()
	today := time.Date(y1, m1, d1, 0, 0, 0, 0, time.Local)
	day := time.Date(y2, m2, d2, 0, 0, 0, 0, time.Local)
	switch diff := int(today.Sub(day).Hours() / 24); {
	case diff == 0:
		return "Today"
	case diff == 1:
		return "Yesterday"
	case diff > 1 && diff < 7:
		return t.Format("Monday")
	case t.Year() == now.Year():
		return t.Format("Mon 2 Jan")
	default:
		return t.Format("2 Jan 2006")
	}
}

// Ago is a short relative time; app.js keeps it fresh in the browser.
func Ago(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
}

func iso(t time.Time) string { return t.Format(time.RFC3339) }

func statusText(s recorder.Status) string {
	switch s.State {
	case recorder.Off:
		return "Watching for new clips"
	case recorder.Connecting:
		return "Connecting to Google"
	case recorder.Recording:
		return "Recording " + strings.Join(s.Active, ", ")
	case recorder.Failed:
		return s.Problem
	}
	if !s.On {
		return "Recording is off"
	}
	return "Listening to " + plural(s.Cameras, "camera")
}

func isFresh(t time.Time) bool { return time.Since(t) < 15*time.Minute }

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return strconv.Itoa(n) + " " + word + "s"
}
