// Package nn runs small convolutional networks from ONNX files in pure Go: no cgo and nothing
// to install. It covers the operations ClipVault's two detectors use, and refuses any others.
package nn

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
)

// The part of the ONNX format that is needed, read straight from its protobuf encoding.

type node struct {
	op      string
	in, out []string
	ints    map[string][]int
	strs    map[string]string
}

type constant struct {
	shape  []int
	floats []float32
	ints   []int
}

type graph struct {
	nodes           []node
	consts          map[string]constant
	inputs, outputs []string
}

var errFormat = errors.New("nn: not a readable ONNX model")

// fields calls f for every field of a protobuf message.
func fields(b []byte, f func(num int, v uint64, data []byte) error) error {
	for len(b) > 0 {
		tag, n := binary.Uvarint(b)
		if n <= 0 {
			return errFormat
		}
		b = b[n:]
		var v uint64
		var data []byte
		switch tag & 7 {
		case 0:
			if v, n = binary.Uvarint(b); n <= 0 {
				return errFormat
			}
			b = b[n:]
		case 1, 5:
			n = 8
			if tag&7 == 5 {
				n = 4
			}
			if len(b) < n {
				return errFormat
			}
			if n == 4 {
				v = uint64(binary.LittleEndian.Uint32(b))
			} else {
				v = binary.LittleEndian.Uint64(b)
			}
			b = b[n:]
		case 2:
			l, n := binary.Uvarint(b)
			if n <= 0 || l > uint64(len(b)-n) {
				return errFormat
			}
			data, b = b[n:n+int(l)], b[n+int(l):]
			if data == nil {
				data = []byte{}
			}
		default:
			return errFormat
		}
		if err := f(int(tag>>3), v, data); err != nil {
			return err
		}
	}
	return nil
}

// numbers reads a repeated integer, which may be packed or not.
func numbers(to *[]int, v uint64, data []byte) error {
	if data == nil {
		*to = append(*to, int(int64(v)))
		return nil
	}
	for len(data) > 0 {
		v, n := binary.Uvarint(data)
		if n <= 0 {
			return errFormat
		}
		*to = append(*to, int(int64(v)))
		data = data[n:]
	}
	return nil
}

func parse(model []byte) (*graph, error) {
	g := &graph{consts: map[string]constant{}}
	err := fields(model, func(num int, _ uint64, data []byte) error {
		if num != 7 {
			return nil
		}
		return fields(data, func(num int, _ uint64, data []byte) error {
			switch num {
			case 1:
				n, err := parseNode(data)
				g.nodes = append(g.nodes, n)
				return err
			case 5:
				name, c, err := parseTensor(data)
				g.consts[name] = c
				return err
			case 11, 12:
				return fields(data, func(k int, _ uint64, s []byte) error {
					if k == 1 && num == 11 {
						g.inputs = append(g.inputs, string(s))
					} else if k == 1 {
						g.outputs = append(g.outputs, string(s))
					}
					return nil
				})
			}
			return nil
		})
	})
	if err == nil && (len(g.nodes) == 0 || len(g.outputs) == 0) {
		err = errFormat
	}
	return g, err
}

func parseNode(b []byte) (node, error) {
	n := node{ints: map[string][]int{}, strs: map[string]string{}}
	err := fields(b, func(num int, _ uint64, data []byte) error {
		switch num {
		case 1:
			n.in = append(n.in, string(data))
		case 2:
			n.out = append(n.out, string(data))
		case 4:
			n.op = string(data)
		case 5:
			var name, str string
			var ints []int
			if err := fields(data, func(num int, v uint64, data []byte) error {
				switch num {
				case 1:
					name = string(data)
				case 4:
					str = string(data)
				case 3, 8:
					return numbers(&ints, v, data)
				}
				return nil
			}); err != nil {
				return err
			}
			n.ints[name], n.strs[name] = ints, str
		}
		return nil
	})
	if err == nil && len(n.out) == 0 {
		err = errFormat
	}
	return n, err
}

func parseTensor(b []byte) (name string, c constant, err error) {
	kind := 0
	var raw []byte
	err = fields(b, func(num int, v uint64, data []byte) error {
		switch num {
		case 1:
			return numbers(&c.shape, v, data)
		case 2:
			kind = int(v)
		case 4:
			if data == nil {
				c.floats = append(c.floats, math.Float32frombits(uint32(v)))
			}
			for ; len(data) >= 4; data = data[4:] {
				c.floats = append(c.floats, math.Float32frombits(binary.LittleEndian.Uint32(data)))
			}
		case 7:
			return numbers(&c.ints, v, data)
		case 8:
			name = string(data)
		case 9:
			raw = data
		}
		return nil
	})
	switch kind {
	case 1:
		for ; len(raw) >= 4; raw = raw[4:] {
			c.floats = append(c.floats, math.Float32frombits(binary.LittleEndian.Uint32(raw)))
		}
	case 7:
		for ; len(raw) >= 8; raw = raw[8:] {
			c.ints = append(c.ints, int(int64(binary.LittleEndian.Uint64(raw))))
		}
	default:
		if err == nil {
			err = fmt.Errorf("nn: number type %d is not supported", kind)
		}
	}
	return name, c, err
}
