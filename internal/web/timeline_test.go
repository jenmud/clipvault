package web

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"clipvault/internal/store"
	"net/http/httptest"

	"github.com/starfederation/datastar-go/datastar"
)

func TestTimeline(t *testing.T) {
	x := newSite(t)
	for i := range 100 {
		x.clip(fmt.Sprintf("c%d_person.mp4", i), i) // number 1 is the newest
	}
	clip := regexp.MustCompile(`data-clip="(\d+)"`)
	get := func(path string) (ids []string, ends string) {
		code, body := x.do("GET", path, "", "")
		if code != 200 {
			t.Fatal(path, code, body)
		}
		for _, m := range clip.FindAllStringSubmatch(body, -1) {
			ids = append(ids, m[1])
		}
		return ids, body[:strings.Index(body, ">")]
	}
	check := func(path string, first, last string, n int, newer, older bool) {
		t.Helper()
		ids, ends := get(path)
		if len(ids) != n || ids[0] != first || ids[n-1] != last {
			t.Errorf("%s: %d clips: %v", path, len(ids), ids)
		}
		if strings.Contains(ends, "data-newer") != newer || strings.Contains(ends, "data-older") != older {
			t.Errorf("%s: %s", path, ends)
		}
	}
	check("/clips/50/timeline", "10", "90", 81, true, true)
	check("/clips/10/timeline?side=newer", "1", "9", 9, false, false)
	check("/clips/50/timeline?side=older", "51", "90", 40, false, true)
	check("/clips/1/timeline", "1", "41", 41, false, true)
	if code, _ := x.do("GET", "/clips/999/timeline", "", ""); code != 404 {
		t.Error("a clip that isn't there:", code)
	}

	// Without a match for the filter, only the open clip is left.
	if ids, _ := get(`/clips/50/timeline?datastar={"seen":"animals"}`); len(ids) != 1 || ids[0] != "50" {
		t.Errorf("filtered: %v", ids)
	}

	// Open players drop a deleted clip.
	w := httptest.NewRecorder()
	if err := x.s.pushRemoved(context.Background(), datastar.NewSSE(w, httptest.NewRequest("GET", "/", nil)), store.Everything, []int64{7}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(w.Body.String(), "#moment-7") {
		t.Error("the timeline keeps a deleted clip")
	}
}
