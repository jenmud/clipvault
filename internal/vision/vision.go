// Package vision finds people, faces, vehicles and animals in clips and follows them from
// frame to frame. It detects faces; it does not recognise whose they are.
//
// Everything runs on this machine, in pure Go; only ffmpeg is needed, to read the video.
package vision

import (
	"math"
	"sort"
	"time"
)

// Version goes up when clips analysed before are worth another look.
const Version = "3"

type Kind string

const (
	Person  Kind = "person"
	Vehicle Kind = "vehicle"
	Animal  Kind = "animal"
	Motion  Kind = "motion" // something moved, and it is none of the above
)

// Result is what was seen in one clip.
type Result struct {
	People int     `json:"people"` // most people in view at the same moment
	Tracks []Track `json:"tracks"`
}

// Track is one person or thing followed through the clip.
type Track struct {
	Kind   Kind    `json:"kind"`
	Label  string  `json:"label"` // "person", "car", "dog", ...
	Score  float64 `json:"score"`
	Points []Point `json:"points"`
	Face   []byte  `json:"face,omitempty"` // JPEG of the clearest view of the face
	FaceAt float64 `json:"face_at,omitempty"`

	Picture []byte `json:"picture,omitempty"` // JPEG of the clearest view of the whole person or thing
}

// Point is where a track was at a time: seconds, then x, y, width, height as parts of the picture.
type Point [5]float64

func (t Track) Start() time.Duration { return seconds(t.Points[0][0]) }
func (t Track) End() time.Duration   { return seconds(t.Points[len(t.Points)-1][0]) }
func seconds(s float64) time.Duration {
	return time.Duration(s * float64(time.Second))
}

func (r Result) Count(k Kind) (n int) {
	for _, t := range r.Tracks {
		if t.Kind == k {
			n++
		}
	}
	return n
}

func (r Result) Faces() (n int) {
	for _, t := range r.Tracks {
		if t.Face != nil {
			n++
		}
	}
	return n
}

// ---------- tracking ----------

type box struct{ x, y, w, h float64 } // parts of the picture

func (b box) cx() float64 { return b.x + b.w/2 }
func (b box) cy() float64 { return b.y + b.h/2 }

func overlap(a, b box) float64 {
	w := math.Min(a.x+a.w, b.x+b.w) - math.Max(a.x, b.x)
	h := math.Min(a.y+a.h, b.y+b.h) - math.Max(a.y, b.y)
	if w <= 0 || h <= 0 {
		return 0
	}
	return w * h / (a.w*a.h + b.w*b.h - w*h)
}

type detection struct {
	box
	kind  Kind
	label string
	score float64
	track *tracked // set by the tracker
}

type tracked struct {
	Track
	last   box
	vx, vy float64 // per second
	seen   float64 // time of the last sighting
	labels map[string]float64
	face   float64 // quality of the best face so far
	pic    float64 // ... and of the best picture
}

const (
	sure    = 0.5 // enough to start a track
	forget  = 2.0 // seconds out of sight before a track ends
	minHits = 3
)

// tracker links detections over time. Confident ones are matched first and may start tracks;
// weak ones only continue a track, which carries people through blur and partial cover.
type tracker struct {
	live, done []*tracked
}

func (tr *tracker) update(t float64, dets []*detection) {
	keep := tr.live[:0]
	for _, k := range tr.live {
		if t-k.seen > forget {
			tr.done = append(tr.done, k)
		} else {
			keep = append(keep, k)
		}
	}
	tr.live = keep

	free := map[*tracked]bool{}
	for _, k := range tr.live {
		free[k] = true
	}
	for _, strong := range []bool{true, false} {
		type pair struct {
			d *detection
			k *tracked
			v float64
		}
		var pairs []pair
		for _, d := range dets {
			if (d.score >= sure) != strong {
				continue
			}
			for _, k := range tr.live {
				if !free[k] || k.Kind != d.kind {
					continue
				}
				dt := t - k.seen
				guess := k.last
				guess.x += k.vx * dt
				guess.y += k.vy * dt
				size := math.Sqrt(guess.w * guess.h)
				far := math.Hypot(guess.cx()-d.cx(), guess.cy()-d.cy()) / size
				grown := math.Sqrt(d.w*d.h) / size
				iou := math.Max(overlap(guess, d.box), overlap(k.last, d.box))
				if (iou > 0.2 || far < 0.5+dt/2) && grown > 0.4 && grown < 2.5 {
					pairs = append(pairs, pair{d, k, iou - far/2})
				}
			}
		}
		sort.SliceStable(pairs, func(i, j int) bool { return pairs[i].v > pairs[j].v })
		for _, p := range pairs {
			if p.d.track == nil && free[p.k] {
				free[p.k] = false
				p.k.add(t, p.d)
			}
		}
	}
	for _, d := range dets {
		if d.track == nil && d.score >= sure {
			k := &tracked{Track: Track{Kind: d.kind}, labels: map[string]float64{}, last: d.box, seen: t}
			k.add(t, d)
			tr.live = append(tr.live, k)
		}
	}
}

func (k *tracked) add(t float64, d *detection) {
	if dt := t - k.seen; dt > 0 {
		k.vx = k.vx/2 + (d.cx()-k.last.cx())/dt/2
		k.vy = k.vy/2 + (d.cy()-k.last.cy())/dt/2
	}
	d.track = k
	k.last, k.seen = d.box, t
	k.Score = math.Max(k.Score, d.score)
	k.labels[d.label] += d.score
	r := func(v float64) float64 { return math.Round(v*1e4) / 1e4 }
	k.Points = append(k.Points, Point{r(t), r(d.x), r(d.y), r(d.w), r(d.h)})
}

// moved reports whether the track went anywhere, as opposed to its box just jittering.
func (k *tracked) moved() bool {
	f := k.Points[0]
	for _, p := range k.Points {
		if math.Hypot(p[1]+p[3]/2-f[1]-f[3]/2, p[2]+p[4]/2-f[2]-f[4]/2) > 0.35*math.Sqrt(f[3]*f[4]) {
			return true
		}
	}
	return false
}

func (tr *tracker) finish() Result {
	r := Result{Tracks: []Track{}}
	atOnce := map[float64]int{}
	for _, k := range append(tr.done, tr.live...) {
		if len(k.Points) < minHits {
			continue
		}
		if !k.moved() {
			// Parked cars would otherwise be "seen" in every clip, and a shrub that
			// half looks like a person stays put.
			if k.Kind == Vehicle || (k.Score < 0.65 && k.Track.Face == nil) {
				continue
			}
		}
		best := 0.0
		for l, v := range k.labels {
			if v > best {
				best, k.Label = v, l
			}
		}
		if k.Kind == Person {
			for _, p := range k.Points {
				atOnce[p[0]]++
				r.People = max(r.People, atOnce[p[0]])
			}
		}
		r.Tracks = append(r.Tracks, k.Track)
	}
	sort.SliceStable(r.Tracks, func(i, j int) bool { return r.Tracks[i].Points[0][0] < r.Tracks[j].Points[0][0] })
	return r
}
