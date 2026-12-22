// Package detect finds objects and faces in pictures with two small neural networks,
// YOLOX and YuNet, from OpenCV's model collection.
package detect

import (
	"fmt"
	"math"
	"sort"

	"clipvault/internal/nn"
)

// Side is the width and height of the picture both networks take.
const Side = 640

// Box is something found in a picture, in pixels.
type Box struct {
	X, Y, W, H, Score float64
	Label             int         // COCO class (objects only)
	Points            [10]float64 // eyes, nose, mouth corners (faces only)
}

type Net struct {
	net *nn.Net
	in  *nn.Tensor
}

func Load(model []byte, threads int) (*Net, error) {
	n, err := nn.Load(model)
	if err != nil {
		return nil, err
	}
	n.Threads = threads
	return &Net{n, &nn.Tensor{Shape: []int{1, 3, Side, Side}, Data: make([]float32, 3*Side*Side)}}, nil
}

func (n *Net) run(m Image) (map[string]*nn.Tensor, error) {
	if m.W != Side || m.H != Side || len(m.Pix) != Side*Side*3 {
		return nil, fmt.Errorf("detectors need a %dx%d picture", Side, Side)
	}
	b, g, r := n.in.Data[:Side*Side], n.in.Data[Side*Side:2*Side*Side], n.in.Data[2*Side*Side:]
	for i := range b {
		p := m.Pix[i*3 : i*3+3]
		b[i], g[i], r[i] = float32(p[0]), float32(p[1]), float32(p[2])
	}
	return n.net.Run(n.in)
}

// Objects reads YOLOX's answer: 8400 rows of centre, size, certainty and 80 classes, each
// relative to a cell of one of three grids.
func (n *Net) Objects(m Image, min float64) ([]Box, error) {
	out, err := n.run(m)
	if err != nil {
		return nil, err
	}
	t := out["output"]
	if t == nil || len(t.Data) != 8400*85 {
		return nil, fmt.Errorf("unexpected answer from the object detector")
	}
	var all []Box
	row := 0
	for _, s := range []int{8, 16, 32} {
		for cell := 0; cell < (Side/s)*(Side/s); cell, row = cell+1, row+1 {
			p := t.Data[row*85 : (row+1)*85]
			if float64(p[4]) < min {
				continue
			}
			c := 0
			for i, v := range p[5:] {
				if v > p[5+c] {
					c = i
				}
			}
			score := float64(p[4] * p[5+c])
			if score < min {
				continue
			}
			all = append(all, box(p, cell, s, score, c))
		}
	}
	return keep(all), nil
}

// Faces reads YuNet's answer: for each of three grids a class score, a certainty, a box and
// five points per cell.
func (n *Net) Faces(m Image, min float64) ([]Box, error) {
	out, err := n.run(m)
	if err != nil {
		return nil, err
	}
	unit := func(v float32) float64 { return math.Min(math.Max(float64(v), 0), 1) }
	var all []Box
	for _, s := range []int{8, 16, 32} {
		g := Side / s
		part := func(name string, per int) []float32 {
			if t := out[fmt.Sprintf("%s_%d", name, s)]; t != nil && len(t.Data) == g*g*per {
				return t.Data
			}
			err = fmt.Errorf("unexpected answer from the face detector")
			return nil
		}
		cls, obj, boxes, points := part("cls", 1), part("obj", 1), part("bbox", 4), part("kps", 10)
		if err != nil {
			return nil, err
		}
		for cell := range cls {
			score := math.Sqrt(unit(cls[cell]) * unit(obj[cell]))
			if score < min {
				continue
			}
			b := box(boxes[cell*4:], cell, s, score, 0)
			for i, v := range points[cell*10 : cell*10+10] {
				at := cell % g
				if i%2 == 1 {
					at = cell / g
				}
				b.Points[i] = (float64(v) + float64(at)) * float64(s)
			}
			all = append(all, b)
		}
	}
	return keep(all), nil
}

func box(p []float32, cell, s int, score float64, label int) Box {
	f, g := float64(s), Side/s
	w, h := math.Exp(float64(p[2]))*f, math.Exp(float64(p[3]))*f
	return Box{X: (float64(p[0])+float64(cell%g))*f - w/2, Y: (float64(p[1])+float64(cell/g))*f - h/2, W: w, H: h, Score: score, Label: label}
}

// keep drops boxes that mostly cover a better one of the same kind.
func keep(all []Box) (out []Box) {
	sort.SliceStable(all, func(i, j int) bool { return all[i].Score > all[j].Score })
next:
	for _, b := range all {
		for _, o := range out {
			if o.Label != b.Label {
				continue
			}
			w := math.Min(b.X+b.W, o.X+o.W) - math.Max(b.X, o.X)
			h := math.Min(b.Y+b.H, o.Y+o.H) - math.Max(b.Y, o.Y)
			if w > 0 && h > 0 && w*h > 0.45*(b.W*b.H+o.W*o.H-w*h) {
				continue next
			}
		}
		if out = append(out, b); len(out) == 200 {
			break
		}
	}
	return out
}
