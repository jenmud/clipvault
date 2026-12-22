package nn

import (
	"errors"
	"fmt"
	"math"
	"slices"
)

type runner = func(n *Net, in []*Tensor) (*Tensor, error)

var errShape = errors.New("inputs don't fit together")

func attr(d node, name string, def ...int) []int {
	if v := d.ints[name]; len(v) > 0 {
		return v
	}
	return def
}

func prepare(d node, consts map[string]constant) (runner, error) {
	fixed := func(i int) []int {
		if i < len(d.in) {
			return consts[d.in[i]].ints
		}
		return nil
	}
	switch d.op {
	case "Conv":
		return prepareConv(d, consts)
	case "Sigmoid":
		return func(n *Net, in []*Tensor) (*Tensor, error) { return n.each(in[0], sigmoid), nil }, nil
	case "SiLU":
		return func(n *Net, in []*Tensor) (*Tensor, error) { return n.each(in[0], silu), nil }, nil
	case "Relu":
		return func(n *Net, in []*Tensor) (*Tensor, error) { return n.each(in[0], relu), nil }, nil
	case "Add":
		return func(n *Net, in []*Tensor) (*Tensor, error) {
			a, b := in[0], in[1]
			if a == nil || b == nil || !slices.Equal(a.Shape, b.Shape) {
				return nil, errShape
			}
			out := n.tensor(a.Shape...)
			y := b.Data[:len(out.Data)]
			for i, x := range a.Data[:len(out.Data)] {
				out.Data[i] = x + y[i]
			}
			return out, nil
		}, nil
	case "Concat":
		return concat(attr(d, "axis", 0)[0]), nil
	case "MaxPool":
		k, s, p := attr(d, "kernel_shape"), attr(d, "strides", 1, 1), attr(d, "pads", 0, 0, 0, 0)
		if len(k) != 2 || k[0] != k[1] || s[0] != s[1] || p[0] != p[1] || p[0] != p[2] || p[0] != p[3] || attr(d, "ceil_mode", 0)[0] != 0 {
			return nil, errors.New("only square, evenly padded pooling is supported")
		}
		return maxPool(k[0], s[0], p[0]), nil
	case "Reshape":
		want := fixed(1)
		if want == nil {
			return nil, errors.New("the shape must be fixed")
		}
		return func(n *Net, in []*Tensor) (*Tensor, error) { return reshape(in[0], want) }, nil
	case "Transpose":
		perm := attr(d, "perm")
		if len(perm) == 0 {
			return nil, errors.New("the order must be given")
		}
		return func(n *Net, in []*Tensor) (*Tensor, error) { return n.transpose(in[0], perm) }, nil
	case "Slice":
		from, to, axes, by := fixed(1), fixed(2), fixed(3), fixed(4)
		if by == nil {
			by = []int{1}
		}
		if len(from) != 1 || len(to) != 1 || len(axes) != 1 || len(by) != 1 || by[0] < 1 || from[0] < 0 || axes[0] < 0 {
			return nil, errors.New("only simple slices are supported")
		}
		return slice(from[0], to[0], axes[0], by[0]), nil
	case "Resize":
		scale := []float32(nil)
		if len(d.in) > 2 {
			scale = consts[d.in[2]].floats
		}
		if d.strs["mode"] != "nearest" || !slices.Equal(scale, []float32{1, 1, 2, 2}) {
			return nil, errors.New("only doubling to the nearest pixel is supported")
		}
		return double, nil
	}
	return nil, errors.New("operation not supported")
}

const chunk = 1 << 15

func (n *Net) each(in *Tensor, f func(dst, src []float32)) *Tensor {
	out := n.tensor(in.Shape...)
	n.parallel((len(in.Data)+chunk-1)/chunk, func(i int) {
		a, b := i*chunk, min((i+1)*chunk, len(in.Data))
		f(out.Data[a:b], in.Data[a:b])
	})
	return out
}

func relu(dst, src []float32) {
	for i, x := range src {
		dst[i] = max(x, 0)
	}
}

func sigmoid(dst, src []float32) {
	k := 0
	if fast {
		k = len(src) &^ 7
		if k > 0 {
			sigmoidAVX2(&dst[0], &src[0], k, 0)
		}
	}
	for i := k; i < len(src); i++ {
		dst[i] = float32(1 / (1 + math.Exp(-float64(src[i]))))
	}
}

func silu(dst, src []float32) {
	k := 0
	if fast {
		k = len(src) &^ 7
		if k > 0 {
			sigmoidAVX2(&dst[0], &src[0], k, 1)
		}
	}
	for i := k; i < len(src); i++ {
		dst[i] = float32(float64(src[i]) / (1 + math.Exp(-float64(src[i]))))
	}
}

func concat(axis int) runner {
	return func(n *Net, in []*Tensor) (*Tensor, error) {
		shape := slices.Clone(in[0].Shape)
		shape[axis] = 0
		for _, t := range in {
			if len(t.Shape) != len(shape) {
				return nil, errShape
			}
			for i, d := range t.Shape {
				if i != axis && d != shape[i] {
					return nil, errShape
				}
			}
			shape[axis] += t.Shape[axis]
		}
		out := n.tensor(shape...)
		outer, pos := size(shape[:axis]), 0
		for o := 0; o < outer; o++ {
			for _, t := range in {
				run := len(t.Data) / outer
				pos += copy(out.Data[pos:], t.Data[o*run:(o+1)*run])
			}
		}
		return out, nil
	}
}

func reshape(in *Tensor, want []int) (*Tensor, error) {
	shape, rest, known := slices.Clone(want), -1, 1
	for i, d := range shape {
		switch d {
		case -1:
			rest = i
			continue
		case 0:
			shape[i] = in.Shape[i]
		}
		known *= shape[i]
	}
	if rest >= 0 && known > 0 {
		shape[rest] = len(in.Data) / known
	}
	if size(shape) != len(in.Data) {
		return nil, fmt.Errorf("can't reshape %v to %v", in.Shape, want)
	}
	return &Tensor{shape, in.Data}, nil
}

func (n *Net) transpose(in *Tensor, perm []int) (*Tensor, error) {
	k := len(in.Shape)
	if len(perm) != k {
		return nil, errShape
	}
	step := make([]int, k)
	for i, s := k-1, 1; i >= 0; i-- {
		step[i] = s
		s *= in.Shape[i]
	}
	shape, by := make([]int, k), make([]int, k)
	for i, p := range perm {
		shape[i], by[i] = in.Shape[p], step[p]
	}
	out := n.tensor(shape...)
	at, from := make([]int, k), 0
	for i := range out.Data {
		out.Data[i] = in.Data[from]
		for j := k - 1; j >= 0; j-- {
			from += by[j]
			if at[j]++; at[j] < shape[j] {
				break
			}
			from -= by[j] * shape[j]
			at[j] = 0
		}
	}
	return out, nil
}

func slice(from, to, axis, by int) runner {
	return func(n *Net, in []*Tensor) (*Tensor, error) {
		t := in[0]
		end := to
		if end < 0 {
			end += t.Shape[axis]
		}
		end = min(end, t.Shape[axis])
		shape := slices.Clone(t.Shape)
		if shape[axis] = (end - from + by - 1) / by; shape[axis] <= 0 {
			return nil, errShape
		}
		out := n.tensor(shape...)
		run, pos := size(t.Shape[axis+1:]), 0
		for o := 0; o < size(t.Shape[:axis]); o++ {
			for i := from; i < end; i += by {
				a := (o*t.Shape[axis] + i) * run
				if run == 1 {
					out.Data[pos] = t.Data[a]
					pos++
				} else {
					pos += copy(out.Data[pos:], t.Data[a:a+run])
				}
			}
		}
		return out, nil
	}
}

func double(n *Net, in []*Tensor) (*Tensor, error) {
	t := in[0]
	c, h, w := t.Shape[0]*t.Shape[1], t.Shape[2], t.Shape[3]
	out := n.tensor(t.Shape[0], t.Shape[1], h*2, w*2)
	n.parallel(c, func(i int) {
		for y := 0; y < h; y++ {
			src := t.Data[(i*h+y)*w:][:w]
			row := out.Data[(i*h*2+y*2)*w*2:][:w*2]
			for x, v := range src {
				row[x*2], row[x*2+1] = v, v
			}
			copy(out.Data[(i*h*2+y*2+1)*w*2:][:w*2], row)
		}
	})
	return out, nil
}

// maxPool looks along the rows first and then down the columns, which costs far less than
// looking at every square in full.
func maxPool(k, s, p int) runner {
	return func(n *Net, in []*Tensor) (*Tensor, error) {
		t := in[0]
		c, h, w := t.Shape[0]*t.Shape[1], t.Shape[2], t.Shape[3]
		oh, ow := (h+2*p-k)/s+1, (w+2*p-k)/s+1
		out := n.tensor(t.Shape[0], t.Shape[1], oh, ow)
		n.parallel(c, func(i int) {
			tmp := make([]float32, h*ow)
			for y := 0; y < h; y++ {
				row := t.Data[(i*h+y)*w:][:w]
				for x := 0; x < ow; x++ {
					tmp[y*ow+x] = slices.Max(row[max(x*s-p, 0):min(x*s-p+k, w)])
				}
			}
			for y := 0; y < oh; y++ {
				dst := out.Data[(i*oh+y)*ow:][:ow]
				a, b := max(y*s-p, 0), min(y*s-p+k, h)
				copy(dst, tmp[a*ow:])
				for a++; a < b; a++ {
					for x, v := range tmp[a*ow:][:ow] {
						dst[x] = max(dst[x], v)
					}
				}
			}
		})
		return out, nil
	}
}
