package nn

import "errors"

// Convolution is nearly all of the work. It is done as a matrix multiplication: each row of one
// matrix holds the weights of an output channel, each column of the other the pixels under the
// filter at one position. Both are repacked so that a small kernel, which works out 6 channels
// at 16 positions, reads memory straight through and stays inside the processor's cache.
const (
	mr    = 6   // channels per kernel call
	nr    = 16  // positions per kernel call
	depth = 256 // weights per pass: 256 x 16 floats fill half a first-level cache
	wide  = 16  // kernel widths handled by one thread at a time
)

type conv struct {
	inC, outC, kh, kw, sh, sw int
	top, left, bottom, right  int
	packed                    []float32 // weights, in groups of mr channels
	bias                      []float32
	single                    []float32 // weights of a filter that treats every channel by itself
}

func prepareConv(d node, consts map[string]constant) (runner, error) {
	if len(d.in) < 2 {
		return nil, errShape
	}
	w := consts[d.in[1]]
	if len(w.shape) != 4 || size(w.shape) != len(w.floats) {
		return nil, errors.New("the weights must be fixed")
	}
	st, pad, dil, groups := attr(d, "strides", 1, 1), attr(d, "pads", 0, 0, 0, 0), attr(d, "dilations", 1, 1), attr(d, "group", 1)[0]
	if len(st) != 2 || len(pad) != 4 || dil[0] != 1 || dil[len(dil)-1] != 1 {
		return nil, errors.New("this kind of convolution is not supported")
	}
	c := &conv{inC: w.shape[1], outC: w.shape[0], kh: w.shape[2], kw: w.shape[3], sh: st[0], sw: st[1],
		top: pad[0], left: pad[1], bottom: pad[2], right: pad[3], bias: make([]float32, w.shape[0])}
	if len(d.in) > 2 {
		if copy(c.bias, consts[d.in[2]].floats) != c.outC {
			return nil, errShape
		}
	}
	if groups > 1 {
		if groups != c.outC || c.inC != 1 || c.kh != 3 || c.kw != 3 || c.sh != 1 || c.sw != 1 || pad[0] != 1 || pad[1] != 1 || pad[2] != 1 || pad[3] != 1 {
			return nil, errors.New("this kind of grouped convolution is not supported")
		}
		c.single = w.floats
		return c.runSingle, nil
	}
	k := c.inC * c.kh * c.kw
	c.packed = make([]float32, (c.outC+mr-1)/mr*mr*k)
	for o := 0; o < c.outC; o++ {
		for i := 0; i < k; i++ {
			c.packed[o/mr*mr*k+i*mr+o%mr] = w.floats[o*k+i]
		}
	}
	return c.run, nil
}

func (c *conv) run(n *Net, in []*Tensor) (*Tensor, error) {
	t := in[0]
	if len(t.Shape) != 4 || t.Shape[0] != 1 || t.Shape[1] != c.inC {
		return nil, errShape
	}
	h, w := t.Shape[2], t.Shape[3]
	oh, ow := (h+c.top+c.bottom-c.kh)/c.sh+1, (w+c.left+c.right-c.kw)/c.sw+1
	out := n.tensor(1, c.outC, oh, ow)
	plane, total := oh*ow, c.inC*c.kh*c.kw
	step := nr * wide
	n.parallel((plane+step-1)/step, func(job int) {
		from, to := job*step, min((job+1)*step, plane)
		panels := (to - from + nr - 1) / nr
		for o := 0; o < c.outC; o++ {
			row := out.Data[o*plane+from : o*plane+to]
			for i := range row {
				row[i] = c.bias[o]
			}
		}
		pixels := make([]float32, panels*nr*min(depth, total))
		var edge [mr * nr]float32
		for k0 := 0; k0 < total; k0 += depth {
			k1 := min(k0+depth, total)
			kn := k1 - k0
			c.gather(pixels, t.Data, h, w, ow, from, to, k0, k1)
			for o := 0; o < c.outC; o += mr {
				weights := c.packed[o*total+k0*mr : o*total+k1*mr]
				for p := 0; p < panels; p++ {
					at := from + p*nr
					px := pixels[p*nr*kn : (p+1)*nr*kn]
					if o+mr <= c.outC && at+nr <= to {
						kernel(kn, weights, px, out.Data[o*plane+at:], plane)
						continue
					}
					edge = [mr * nr]float32{}
					kernel(kn, weights, px, edge[:], nr)
					for r := 0; r < min(mr, c.outC-o); r++ {
						dst := out.Data[(o+r)*plane+at : (o+r)*plane+min(at+nr, to)]
						for i := range dst {
							dst[i] += edge[r*nr+i]
						}
					}
				}
			}
		}
	})
	return out, nil
}

// gather lays out, for output positions from..to, the pixels that weights k0..k1 apply to.
func (c *conv) gather(dst, src []float32, h, w, ow, from, to, k0, k1 int) {
	kn := k1 - k0
	for k := k0; k < k1; k++ {
		ch, ky, kx := k/(c.kh*c.kw), k/c.kw%c.kh, k%c.kw
		for at := from; at < to; {
			oy, ox := at/ow, at%ow
			p := at - from
			// the rest of this output row, or of this kernel width, whichever ends first
			run := min(ow-ox, nr-p%nr, to-at)
			d := dst[p/nr*nr*kn+(k-k0)*nr+p%nr:][:run]
			y, x := oy*c.sh+ky-c.top, ox*c.sw+kx-c.left
			switch {
			case y < 0 || y >= h:
				clear(d)
			case c.sw == 1 && x >= 0 && x+run <= w:
				copy(d, src[(ch*h+y)*w+x:])
			default:
				row := src[(ch*h+y)*w:][:w]
				for i := range d {
					if x >= 0 && x < w {
						d[i] = row[x]
					} else {
						d[i] = 0
					}
					x += c.sw
				}
			}
			at += run
		}
		if tail := (to - from) % nr; tail != 0 {
			clear(dst[(to-from)/nr*nr*kn+(k-k0)*nr+tail:][:nr-tail])
		}
	}
}

// kernel adds the product of mr rows of weights and nr columns of pixels to c.
func kernel(k int, a, b, c []float32, stride int) {
	_, _, _ = a[k*mr-1], b[k*nr-1], c[(mr-1)*stride+nr-1]
	if fast {
		kernelAVX2(k, &a[0], &b[0], &c[0], stride)
		return
	}
	for r := 0; r < mr; r++ {
		var sum [nr]float32
		for i := 0; i < k; i++ {
			x, px := a[i*mr+r], (*[nr]float32)(b[i*nr:])
			for j := range sum {
				sum[j] += x * px[j]
			}
		}
		for j, v := range sum {
			c[r*stride+j] += v
		}
	}
}

// runSingle applies one 3x3 filter to each channel.
func (c *conv) runSingle(n *Net, in []*Tensor) (*Tensor, error) {
	t := in[0]
	if len(t.Shape) != 4 || t.Shape[0] != 1 || t.Shape[1] != c.outC {
		return nil, errShape
	}
	h, w := t.Shape[2], t.Shape[3]
	out := n.tensor(1, c.outC, h, w)
	n.parallel(c.outC, func(o int) {
		pad := make([]float32, (h+2)*(w+2)) // the channel with a border of zeros
		for y := 0; y < h; y++ {
			copy(pad[(y+1)*(w+2)+1:], t.Data[(o*h+y)*w:][:w])
		}
		f, b := (*[9]float32)(c.single[o*9:]), c.bias[o]
		for y := 0; y < h; y++ {
			r0, r1, r2 := pad[y*(w+2):][:w+2], pad[(y+1)*(w+2):][:w+2], pad[(y+2)*(w+2):][:w+2]
			dst := out.Data[(o*h+y)*w:][:w]
			for x := range dst {
				a, m, z := (*[3]float32)(r0[x:]), (*[3]float32)(r1[x:]), (*[3]float32)(r2[x:])
				dst[x] = b + a[0]*f[0] + a[1]*f[1] + a[2]*f[2] + m[0]*f[3] + m[1]*f[4] + m[2]*f[5] + z[0]*f[6] + z[1]*f[7] + z[2]*f[8]
			}
		}
	})
	return out, nil
}
