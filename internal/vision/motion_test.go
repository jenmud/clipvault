package vision

import (
	"math"
	"testing"
)

// scene is thirty seconds of a patterned garden that slowly gets darker, with leaves that
// sway. draw may change a picture before it is looked at.
func scene(draw func(t float64, set func(x, y, v int))) *motion {
	m := &motion{}
	for i := 0; i < 120; i++ {
		t := float64(i) / 4
		g := make([]int16, motionCols*motionRows)
		for c := range g {
			x, y := c%motionCols, c/motionCols
			if y < 20 {
				x += i % 2 // swaying
			}
			g[c] = int16(float64(300+(x*7+y*13)%5*60) * (1 - 0.01*t))
		}
		if draw != nil {
			draw(t, func(x, y, v int) {
				if x >= 0 && x < motionCols && y >= 0 && y < motionRows {
					g[y*motionCols+x] = int16(v)
				}
			})
		}
		m.at, m.grids = append(m.at, t), append(m.grids, g)
	}
	return m
}

func block(set func(x, y, v int), x0, y0, w, h, v int) {
	for y := y0; y < y0+h; y++ {
		for x := x0; x < x0+w; x++ {
			set(x, y, v)
		}
	}
}

func TestMotion(t *testing.T) {
	if got := scene(nil).tracks(nil); len(got) != 0 {
		t.Errorf("light and leaves are not movement: %+v", got)
	}

	// Something small crosses from the first picture on.
	walk := scene(func(t float64, set func(x, y, v int)) {
		if t < 8 {
			block(set, int(t*10), 30, 6, 10, 900)
		}
	})
	got := walk.tracks(nil)
	if len(got) != 1 || got[0].Kind != Motion || got[0].Points[0][0] != 0 || got[0].End().Seconds() < 7 {
		t.Fatalf("walk: %+v", got)
	}
	for _, p := range got[0].Points {
		if math.Abs(p[1]-math.Floor(p[0]*10)/motionCols) > 0.03 || math.Abs(p[2]-30.0/motionRows) > 0.03 {
			t.Errorf("box in the wrong place: %v", p)
		}
	}
	// The same thing already has a name.
	if again := walk.tracks([]Track{{Kind: Animal, Points: got[0].Points}}); len(again) != 0 {
		t.Errorf("marked twice: %+v", again)
	}

	// Large, and gone without crossing the picture.
	if got := scene(func(t float64, set func(x, y, v int)) {
		if t < 2 {
			block(set, 50, 30, 20, 14, 900)
		}
	}).tracks(nil); len(got) != 1 {
		t.Errorf("large: %+v", got)
	}

	// Night vision switches on, halfway or just after the start.
	for _, at := range []float64{15, 3} {
		if got := scene(func(t float64, set func(x, y, v int)) {
			if t > at {
				for c := range motionCols * motionRows {
					set(c%motionCols, c/motionCols, (c*37)%900)
				}
			}
		}).tracks(nil); len(got) != 0 {
			t.Errorf("night vision at %v s: %d tracks", at, len(got))
		}
	}

	// Clips of nothing, one picture, or less than a window must not break it.
	for _, n := range []int{0, 1, 5} {
		m := scene(nil)
		m.at, m.grids = m.at[:n], m.grids[:n]
		if got := m.tracks(nil); len(got) != 0 {
			t.Errorf("%d pictures: %+v", n, got)
		}
	}
}
