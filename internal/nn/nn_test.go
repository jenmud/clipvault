package nn

import (
	"math"
	"math/rand"
	"testing"
)

func random(n int) []float32 {
	r := rand.New(rand.NewSource(int64(n)))
	out := make([]float32, n)
	for i := range out {
		out[i] = float32(r.NormFloat64())
	}
	return out
}

// Every shape of convolution is compared with the definition, worked out the slow way.
func TestConv(t *testing.T) {
	for _, c := range []struct{ in, out, k, stride, pad, h, w, groups int }{
		{3, 32, 3, 2, 1, 64, 48, 1}, {40, 7, 1, 1, 0, 9, 11, 1}, {64, 65, 3, 1, 1, 13, 17, 1}, {5, 6, 3, 1, 0, 5, 5, 1},
		{1, 1, 1, 1, 0, 1, 1, 1}, {12, 12, 3, 1, 1, 10, 20, 12}, {33, 12, 3, 2, 1, 7, 40, 1},
	} {
		per := c.in / c.groups
		w, b, x := random(c.out*per*c.k*c.k), random(c.out), random(c.in*c.h*c.w)
		run, err := prepareConv(node{in: []string{"x", "w", "b"}, ints: map[string][]int{"strides": {c.stride, c.stride}, "pads": {c.pad, c.pad, c.pad, c.pad}, "group": {c.groups}}},
			map[string]constant{"w": {shape: []int{c.out, per, c.k, c.k}, floats: w}, "b": {shape: []int{c.out}, floats: b}})
		if err != nil {
			t.Fatal(err)
		}
		for _, threads := range []int{1, 3} {
			got, err := run(&Net{Threads: threads}, []*Tensor{{[]int{1, c.in, c.h, c.w}, x}})
			if err != nil {
				t.Fatal(err)
			}
			oh, ow := (c.h+2*c.pad-c.k)/c.stride+1, (c.w+2*c.pad-c.k)/c.stride+1
			if len(got.Data) != c.out*oh*ow {
				t.Fatalf("%+v: shape %v", c, got.Shape)
			}
			for i, v := range got.Data {
				o, y, xx := i/(oh*ow), i/ow%oh, i%ow
				want := float64(b[o])
				for j := 0; j < per*c.k*c.k; j++ {
					sy, sx := y*c.stride+j/c.k%c.k-c.pad, xx*c.stride+j%c.k-c.pad
					if sy >= 0 && sy < c.h && sx >= 0 && sx < c.w {
						want += float64(w[o*per*c.k*c.k+j]) * float64(x[((o/(c.out/c.groups)*per+j/(c.k*c.k))*c.h+sy)*c.w+sx])
					}
				}
				if math.Abs(want-float64(v)) > 1e-3 {
					t.Fatalf("%+v at %d: %v, want %v", c, i, v, want)
				}
			}
		}
	}
}

func TestSigmoid(t *testing.T) {
	x := append(random(1003), 0, 200, -200, 88, -88, 20, -20)
	s, m := make([]float32, len(x)), make([]float32, len(x))
	sigmoid(s, x)
	silu(m, x)
	for i, v := range x {
		want := 1 / (1 + math.Exp(-float64(v)))
		if math.Abs(float64(s[i])-want) > 1e-6 || math.Abs(float64(m[i])-want*float64(v)) > 1e-5 {
			t.Errorf("%v: %v and %v, want %v", v, s[i], m[i], want)
		}
	}
}

func TestDamagedModels(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	for i := 0; i < 20000; i++ {
		b := make([]byte, r.Intn(60))
		r.Read(b)
		if len(b) > 2 {
			b[0], b[1] = 0x3a, byte(len(b)-2) // the field that holds the network
		}
		if n, err := Load(b); err == nil {
			_, _ = n.Run(&Tensor{[]int{1, 1, 2, 2}, make([]float32, 4)})
		}
	}
}
