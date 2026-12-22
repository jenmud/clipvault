package nn

import (
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
)

// Tensor is a block of numbers. Pictures are batch, channel, height, width.
type Tensor struct {
	Shape []int
	Data  []float32
}

func size(shape []int) int {
	n := 1
	for _, d := range shape {
		n *= d
	}
	return n
}

// Net is a loaded model. It must not be used from two goroutines at once.
type Net struct {
	Threads int

	in, out []string
	steps   []step
	fixed   map[string]*Tensor
	last    map[string]int // the step after which a value is no longer needed
	spare   [][]float32
}

type step struct {
	node
	run func(n *Net, in []*Tensor) (*Tensor, error)
}

// Load reads an ONNX model and prepares it. Unsupported operations are reported here.
func Load(model []byte) (*Net, error) {
	g, err := parse(model)
	if err != nil {
		return nil, err
	}
	n := &Net{Threads: runtime.NumCPU(), fixed: map[string]*Tensor{}, last: map[string]int{}, out: g.outputs}
	for _, name := range g.inputs {
		if _, ok := g.consts[name]; !ok {
			n.in = append(n.in, name)
		}
	}
	if len(n.in) != 1 {
		return nil, fmt.Errorf("nn: want a model with one input, this has %d", len(n.in))
	}
	uses := map[string]int{}
	for _, d := range g.nodes {
		for _, i := range d.in {
			uses[i]++
		}
	}
	for _, o := range g.outputs {
		uses[o]++
	}
	for i := 0; i < len(g.nodes); i++ {
		d := g.nodes[i]
		// x * sigmoid(x) is so common that it is worth doing in one go.
		if d.op == "Sigmoid" && uses[d.out[0]] == 1 && i+1 < len(g.nodes) {
			if m := g.nodes[i+1]; m.op == "Mul" && len(m.in) == 2 && (m.in[0] == d.in[0] && m.in[1] == d.out[0] || m.in[1] == d.in[0] && m.in[0] == d.out[0]) {
				d = node{op: "SiLU", in: d.in, out: m.out}
				i++
			}
		}
		run, err := prepare(d, g.consts)
		if err != nil {
			return nil, fmt.Errorf("nn: %s %s: %w", d.op, d.out[0], err)
		}
		n.steps = append(n.steps, step{d, run})
	}
	for name, c := range g.consts {
		if c.floats != nil {
			n.fixed[name] = &Tensor{c.shape, c.floats}
		}
	}
	for i, s := range n.steps {
		for _, name := range s.in {
			n.last[name] = i
		}
	}
	for _, name := range n.out {
		n.last[name] = len(n.steps)
	}
	return n, nil
}

// Run returns the model's outputs by name.
func (n *Net) Run(in *Tensor) (out map[string]*Tensor, err error) {
	defer func() { // a model that doesn't fit its input shows up as an index error
		if r := recover(); r != nil {
			err = fmt.Errorf("nn: %v", r)
		}
	}()
	vals := map[string]*Tensor{n.in[0]: in}
	for i, s := range n.steps {
		args := make([]*Tensor, 0, len(s.in))
		for _, name := range s.in {
			t := vals[name]
			if t == nil {
				t = n.fixed[name]
			}
			args = append(args, t) // nil for settings that prepare has already read
		}
		r, err := s.run(n, args)
		if err != nil {
			return nil, fmt.Errorf("nn: %s %s: %w", s.op, s.node.out[0], err)
		}
		vals[s.node.out[0]] = r
		for _, name := range s.in {
			if t := vals[name]; t != nil && n.last[name] == i && name != n.in[0] {
				n.free(t, vals, name)
			}
		}
	}
	out = map[string]*Tensor{}
	for _, name := range n.out {
		out[name] = vals[name]
	}
	return out, nil
}

// free keeps the memory for the next result, unless a reshaped view still uses it.
func (n *Net) free(t *Tensor, vals map[string]*Tensor, name string) {
	delete(vals, name)
	if len(t.Data) == 0 {
		return
	}
	for _, o := range vals {
		if len(o.Data) > 0 && &o.Data[0] == &t.Data[0] {
			return
		}
	}
	n.spare = append(n.spare, t.Data[:cap(t.Data)])
}

// tensor returns an uninitialised tensor.
func (n *Net) tensor(shape ...int) *Tensor {
	want, best := size(shape), -1
	for i, s := range n.spare {
		if cap(s) >= want && cap(s) <= want*2 && (best < 0 || cap(s) < cap(n.spare[best])) {
			best = i
		}
	}
	if best < 0 {
		return &Tensor{shape, make([]float32, want)}
	}
	d := n.spare[best][:want]
	n.spare = append(n.spare[:best], n.spare[best+1:]...)
	return &Tensor{shape, d}
}

// parallel runs f for every i below count on the net's threads.
func (n *Net) parallel(count int, f func(i int)) {
	w := min(n.Threads, count)
	if w <= 1 {
		for i := 0; i < count; i++ {
			f(i)
		}
		return
	}
	var next atomic.Int64
	var wg sync.WaitGroup
	var bad atomic.Value
	for ; w > 0; w-- {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() {
				if r := recover(); r != nil {
					bad.Store(fmt.Sprint(r))
				}
			}()
			for i := int(next.Add(1)) - 1; i < count; i = int(next.Add(1)) - 1 {
				f(i)
			}
		}()
	}
	wg.Wait()
	if r := bad.Load(); r != nil {
		panic(r)
	}
}
