package web

import (
	"context"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/starfederation/datastar-go/datastar"

	"clipvault/internal/events"
	"clipvault/internal/store"
	"clipvault/internal/vision"
)

func TestNewClipsAreMarked(t *testing.T) {
	x, ctx := newSite(t), context.Background()
	ch, stop := x.s.broker.Subscribe()
	defer stop()
	dog := x.clip("a_person.mp4", 0)
	x.clip("b_motion.mp4", 1)
	box := []vision.Point{{0, .1, .1, .2, .2}}
	if err := x.st.SaveSeen(ctx, vision.Clip{ID: dog, ModTime: time.UnixMilli(1)}, vision.Result{People: 2, Tracks: []vision.Track{
		{Kind: vision.Motion, Label: "movement", Points: box},
		{Kind: vision.Animal, Label: "dog", Points: box},
		{Kind: vision.Person, Label: "person", Points: box}, {Kind: vision.Person, Label: "person", Points: box}}}); err != nil {
		t.Fatal(err)
	}

	_, page := x.do("GET", "/", "", "")
	for _, want := range []string{"2 new clips", "Person, Dog, 1 still being searched", "2 people", "Searching…", "track-animal", "Mark all as watched"} {
		if !strings.Contains(page, want) {
			t.Errorf("the page lacks %q", want)
		}
	}
	if n := strings.Count(page, "clip-unwatched"); n != 2 {
		t.Errorf("%d clips are marked, want 2", n)
	}

	path := "/clips/" + strconv.FormatInt(dog, 10)
	if _, player := x.do("GET", path+"/play", "", ""); !strings.Contains(player, path+"/watched") {
		t.Error("the player doesn't report a new clip as watched")
	}
	if code, _ := x.do("POST", path+"/watched", "application/json", "{}"); code != 204 {
		t.Fatal(code)
	}
	if _, player := x.do("GET", path+"/play", "", ""); strings.Contains(player, path+"/watched") {
		t.Error("the player reports a watched clip again")
	}

	// Other pages this user has open follow, and nobody else's.
	ev := <-ch
	if ev.Kind != events.Watched || len(ev.IDs) != 1 || ev.IDs[0] != dog {
		t.Fatalf("got %+v", ev)
	}
	push := func(ev events.Event) string {
		w := httptest.NewRecorder()
		if err := x.s.pushWatched(ctx, datastar.NewSSE(w, httptest.NewRequest("GET", "/", nil)), store.Everything, ev); err != nil {
			t.Fatal(err)
		}
		return w.Body.String()
	}
	if s := push(ev); !strings.Contains(s, "1 new clip") || !strings.Contains(s, "clip-"+strconv.FormatInt(dog, 10)) {
		t.Error("open pages don't follow")
	}
	ev.User = "someone else"
	if s := push(ev); strings.Contains(s, "clip-") {
		t.Error("someone else's page changed")
	}

	x.do("POST", "/clips/watched", "application/json", "{}")
	if _, page := x.do("GET", "/", "", ""); strings.Contains(page, "clip-unwatched") || strings.Contains(page, "Mark all") {
		t.Error("clips are still marked after marking all as watched")
	}
	if code, _ := x.do("POST", "/clips/999/watched", "application/json", "{}"); code != 404 {
		t.Errorf("a clip that isn't there: %d", code)
	}
}
