package vision

import (
	"math"
	"slices"
	"sort"

	"clipvault/internal/vision/detect"
)

// Movement is found by comparing each picture with what every spot looks like in the seconds
// around it. Clips often start with something already moving, so this waits until the clip is
// over: the first picture is no better a background than any other. The background follows the
// time because cameras keep adjusting their brightness.

const (
	motionCols, motionRows = 96, 54
	motionWindow           = 12.0 // seconds of clip that make up a background
	motionLeast            = 40   // change in brightness that counts, of 1020
	motionCells            = 6    // fewer changed cells than this are noise
	motionMost             = 5    // tracks shown per clip
	motionLarge            = 0.02 // part of the picture
)

type motion struct {
	at    []float64
	grids [][]int16
}

func (m *motion) add(t float64, img detect.Image) {
	g := make([]int16, motionCols*motionRows)
	for i, v := range average(img, motionCols, motionRows, 2) {
		g[i] = int16(v)
	}
	m.at, m.grids = append(m.at, t), append(m.grids, g)
}

// tracks follows everything that moved, apart from what is already known.
func (m *motion) tracks(known []Track) []Track {
	var tr tracker
	from, to := 0, 0
	for i, t := range m.at {
		// Centred on now, but always a whole window, also at either end of the clip. It is
		// worked out for every picture, so that a sudden change of light doesn't linger.
		start := max(0, min(t-motionWindow/2, m.at[len(m.at)-1]-motionWindow))
		for m.at[from] < start {
			from++
		}
		for to < len(m.at) && m.at[to] <= start+motionWindow {
			to++
		}
		usual, noise := background(m.grids[from:to])
		tr.update(t, moving(m.grids[i], usual, noise))
	}
	type found struct {
		Track
		size float64
	}
	var all []found
	for _, k := range append(tr.done, tr.live...) {
		if len(k.Points) < minHits {
			continue
		}
		area := 0.0
		for _, p := range k.Points {
			area += p[3] * p[4]
		}
		// Small things that stay put are a branch in the wind or a flickering light. A large
		// one counts anyway: it may step out of view without crossing the picture.
		if !k.moved() && area/float64(len(k.Points)) < motionLarge {
			continue
		}
		f := found{Track: k.Track}
		f.Label, f.Points = "movement", nil
		for _, p := range k.Points {
			if !covered(p, known) {
				f.Points = append(f.Points, p)
				f.size += p[3] * p[4]
			}
		}
		if len(f.Points) >= minHits {
			all = append(all, f)
		}
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].size > all[j].size })
	var out []Track
	for _, f := range all[:min(len(all), motionMost)] {
		out = append(out, f.Track)
	}
	return out
}

// background gives each cell's usual brightness, and how much it varies by itself.
func background(grids [][]int16) (usual, noise []int) {
	usual, noise = make([]int, motionCols*motionRows), make([]int, motionCols*motionRows)
	v := make([]int16, len(grids))
	for c := range usual {
		for i, g := range grids {
			v[i] = g[c]
		}
		slices.Sort(v)
		mid := v[len(v)/2]
		for i, g := range grids {
			v[i] = max(g[c]-mid, mid-g[c])
		}
		slices.Sort(v)
		usual[c], noise[c] = int(mid), int(v[len(v)/2])
	}
	return usual, noise
}

// moving finds the areas of a picture that differ from the background.
func moving(g []int16, usual, noise []int) []*detection {
	gain, light := exposure(g, usual)
	on, n := make([]bool, len(g)), 0
	for c := range g {
		// A leaf that sways, or a picture that turns sharper, shows what was right beside it.
		lo, hi := math.Inf(1), math.Inf(-1)
		x, y := c%motionCols, c/motionCols
		for ny := max(y-1, 0); ny <= min(y+1, motionRows-1); ny++ {
			for nx := max(x-1, 0); nx <= min(x+1, motionCols-1); nx++ {
				v := gain*float64(usual[ny*motionCols+nx]) + light
				lo, hi = min(lo, v), max(hi, v)
			}
		}
		if v := float64(g[c]); max(lo-v, v-hi) > float64(max(motionLeast, 6*noise[c])) {
			on[c] = true
			n++
		}
	}
	if n > len(g)*4/10 {
		return nil // a switch to night vision, not something moving
	}
	var out []*detection
	for c := range on {
		if !on[c] {
			continue
		}
		x0, y0, x1, y1, size := motionCols, motionRows, 0, 0, 0
		todo := []int{c}
		on[c] = false
		for len(todo) > 0 {
			p := todo[len(todo)-1]
			todo = todo[:len(todo)-1]
			x, y := p%motionCols, p/motionCols
			x0, y0, x1, y1, size = min(x0, x), min(y0, y), max(x1, x), max(y1, y), size+1
			for ny := max(y-2, 0); ny <= min(y+2, motionRows-1); ny++ { // across small gaps
				for nx := max(x-2, 0); nx <= min(x+2, motionCols-1); nx++ {
					if q := ny*motionCols + nx; on[q] {
						on[q] = false
						todo = append(todo, q)
					}
				}
			}
		}
		if size >= motionCells {
			b := box{float64(x0) / motionCols, float64(y0) / motionRows, float64(x1-x0+1) / motionCols, float64(y1-y0+1) / motionRows}
			out = append(out, &detection{box: b, kind: Motion, label: "movement", score: 1})
		}
	}
	return out
}

// exposure finds how the camera brightened or darkened the whole picture against the background,
// leaving out the parts that changed for another reason.
func exposure(g []int16, usual []int) (gain, light float64) {
	gain = 1
	limit := math.Inf(1)
	for range 4 {
		var n, sx, sy, sxx, sxy, off float64
		for c := range g {
			x, y := float64(usual[c]), float64(g[c])
			d := math.Abs(y - gain*x - light)
			if d > limit {
				continue
			}
			n, sx, sy, sxx, sxy, off = n+1, sx+x, sy+y, sxx+x*x, sxy+x*y, off+d
		}
		if n < float64(len(g))/4 {
			break
		}
		if v := n*sxx - sx*sx; v > n*n { // otherwise too even a picture to tell gain by
			gain = min(max((n*sxy-sx*sy)/v, 0.5), 2)
		}
		light = (sy - gain*sx) / n
		limit = max(2.5*off/n, 12)
	}
	return gain, light
}

// covered reports whether something with a name was there at the time, so that it isn't marked twice.
func covered(p Point, known []Track) bool {
	for _, k := range known {
		for _, q := range k.Points {
			if math.Abs(q[0]-p[0]) > 0.6 {
				continue
			}
			w := math.Min(p[1]+p[3], q[1]+q[3]) - math.Max(p[1], q[1])
			h := math.Min(p[2]+p[4], q[2]+q[4]) - math.Max(p[2], q[2])
			if w > 0 && h > 0 && w*h > 0.4*math.Min(p[3]*p[4], q[3]*q[4]) {
				return true
			}
		}
	}
	return false
}
