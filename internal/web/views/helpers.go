package views

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"clipvault/internal/health"
	"clipvault/internal/recorder"
	"clipvault/internal/store"
)

// AssetVersion changes with the scripts and styles, so that browsers don't use old ones after an update.
var AssetVersion string

func asset(path string) string { return "/assets/" + path + "?v=" + AssetVersion }

type Section struct {
	Device  store.Device
	Clips   []store.Clip
	HasMore bool
}

type LibraryVM struct {
	Totals    store.Totals
	Devices   []store.Device
	Sections  []Section
	Retention time.Duration
	Version   int64
	Status    recorder.Status
	Seen      store.Filter     // only clips with these in them
	Sightings []store.Sighting // pictures to pick clips by
	Vision    bool             // clips are being analysed
	Camera    string           // camera picked when the page loads
	Problems  []health.Problem
	Live      []recorder.LiveCamera
	Limit     int64  // most bytes the clips may take up, 0 = no limit
	User      string // who is signed in, "" when sign-in is off
	Admin     bool
}

func filterName(f store.Filter) string {
	if f == store.Everything {
		return "Everything"
	}
	return strings.ToUpper(string(f[:1])) + string(f[1:])
}

// filters leaves out the ones that need clips to be searched.
func filters(vision bool) []store.Filter {
	if vision {
		return store.Filters
	}
	return []store.Filter{store.Everything, store.Kept}
}

func keepAction(c store.Clip) string {
	on := "1"
	if c.Kept {
		on = "0"
	}
	return "@post('/clips/" + id(c.ID) + "/keep?on=" + on + "')"
}

func deleteAction(c store.Clip) string { return "@post('/clips/" + id(c.ID) + "/delete')" }

func storageHint(retention time.Duration, limit int64) string {
	if limit > 0 {
		return "of " + HumanBytes(limit)
	}
	return "kept for " + retentionDays(retention)
}

func filterAction(f store.Filter) string {
	return "location.href = '/?seen=" + string(f) + "&cam=' + $device"
}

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

// found lists what to print on a clip's card.
func found(c store.Clip) (out []string) {
	t := c.Trigger()
	if !c.Seen.Done() {
		if t != "" {
			out = append(out, t)
		}
		return out
	}
	if t == "doorbell" || t == "manual" {
		out = append(out, t)
	}
	switch s := c.Seen; {
	case s.People == 1:
		out = append(out, "person")
	case s.People > 1:
		out = append(out, strconv.Itoa(s.People)+" people")
	}
	if c.Seen.Vehicles > 0 {
		out = append(out, "vehicle")
	}
	if c.Seen.Animals > 0 {
		out = append(out, "animal")
	}
	if len(out) == 0 && t != "" {
		out = append(out, t)
	}
	return out
}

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
	return &s.Clips[len(s.Clips)-1]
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
	return fmt.Sprintf("{device: '%s', open: false, sure: false, ver: %d, seen: '%s'}", vm.Camera, vm.Version, vm.Seen)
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

func retentionDays(d time.Duration) string {
	days := d.Hours() / 24
	if days == float64(int(days)) {
		return fmt.Sprintf("%d days", int(days))
	}
	return d.String()
}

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
	return "Listening to " + plural(s.Cameras, "camera")
}

func isFresh(t time.Time) bool { return time.Since(t) < 15*time.Minute }

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return strconv.Itoa(n) + " " + word + "s"
}
