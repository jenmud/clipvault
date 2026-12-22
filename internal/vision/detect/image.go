package detect

import (
	"errors"
	"math"
)

// Image is packed BGR.
type Image struct {
	W, H int
	Pix  []byte
}

func NewImage(w, h int, fill byte) Image {
	m := Image{w, h, make([]byte, w*h*3)}
	for i := range m.Pix {
		m.Pix[i] = fill
	}
	return m
}

// Paste scales the area x,y,w,h of src into the area dx,dy,dw,dh of m. Shrinking averages every
// pixel it covers; enlarging draws a smooth curve through the nearest four.
func (m Image) Paste(src Image, x, y, w, h, dx, dy, dw, dh int) error {
	if w <= 0 || h <= 0 || dw <= 0 || dh <= 0 || x < 0 || y < 0 || dx < 0 || dy < 0 ||
		x+w > src.W || y+h > src.H || dx+dw > m.W || dy+dh > m.H || len(src.Pix) < src.W*src.H*3 || len(m.Pix) < m.W*m.H*3 {
		return errors.New("area out of range")
	}
	across, down := weigh(w, dw), weigh(h, dh)
	rows := map[int][]float32{} // source rows already scaled across
	line := make([]float32, dw*3)
	oldest := 0
	for j, d := range down {
		clear(line)
		for k, f := range d.by {
			sy := min(max(d.from+k, 0), h-1)
			r := rows[sy]
			if r == nil {
				r = make([]float32, dw*3)
				in := src.Pix[((y+sy)*src.W+x)*3:][:w*3]
				for i, a := range across {
					var b, g, c float32
					for k, f := range a.by {
						p := min(max(a.from+k, 0), w-1) * 3
						b += f * float32(in[p])
						g += f * float32(in[p+1])
						c += f * float32(in[p+2])
					}
					r[i*3], r[i*3+1], r[i*3+2] = b, g, c
				}
				rows[sy] = r
			}
			for i, v := range r {
				line[i] += f * v
			}
		}
		for ; oldest < d.from; oldest++ { // later lines only look further down
			delete(rows, oldest)
		}
		out := m.Pix[((dy+j)*m.W+dx)*3:][:dw*3]
		for i, v := range line {
			out[i] = byte(min(max(v+0.5, 0), 255))
		}
	}
	return nil
}

type weights struct {
	from int
	by   []float32
}

// weigh says which of n old pixels make up each of m new ones.
func weigh(n, m int) []weights {
	out := make([]weights, m)
	scale := float64(n) / float64(m)
	for i := range out {
		if scale > 1 {
			a, b := float64(i)*scale, math.Min(float64(i+1)*scale, float64(n))
			w := weights{from: int(a)}
			for p := int(a); float64(p) < b-1e-6; p++ {
				w.by = append(w.by, float32((math.Min(b, float64(p+1))-math.Max(a, float64(p)))/(b-a)))
			}
			out[i] = w
			continue
		}
		at := (float64(i)+0.5)*scale - 0.5
		p := math.Floor(at)
		out[i].from = int(p) - 1
		for k := -1.0; k <= 2; k++ {
			const a = -0.75
			d := math.Abs(at - p - k)
			f := ((a+2)*d-(a+3))*d*d + 1
			if d > 1 {
				f = ((a*d-5*a)*d+8*a)*d - 4*a
			}
			out[i].by = append(out[i].by, float32(f))
		}
	}
	return out
}
