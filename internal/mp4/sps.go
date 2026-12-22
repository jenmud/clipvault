package mp4

import "errors"

// spsInfo is what the file header needs from an H.264 sequence parameter set.
type spsInfo struct {
	width, height                  uint32
	high                           bool // a High profile, which carries the three fields below
	chroma, lumaDepth, chromaDepth uint32
}

var errSPS = errors.New("mp4: unreadable H.264 parameters")

// parseSPS follows section 7.3.2.1.1 of the H.264 specification up to the picture size.
func parseSPS(nal []byte) (s spsInfo, err error) {
	if len(nal) < 5 {
		return s, errSPS
	}
	r := &bits{}
	for i, zeros := 1, 0; i < len(nal); i++ { // drop the escape bytes: 00 00 03 -> 00 00
		if zeros >= 2 && nal[i] == 3 {
			zeros = 0
			continue
		}
		if nal[i] == 0 {
			zeros++
		} else {
			zeros = 0
		}
		r.b = append(r.b, nal[i])
	}
	profile := r.u(8)
	r.u(16) // constraints, level
	r.ue()  // id
	s.chroma = 1
	separate := false
	switch profile {
	case 100, 110, 122, 244, 44, 83, 86, 118, 128, 138, 139, 134, 135:
		s.high = profile == 100 || profile == 110 || profile == 122 || profile == 244
		if s.chroma = r.ue(); s.chroma == 3 {
			separate = r.u(1) == 1
		}
		s.lumaDepth, s.chromaDepth = r.ue(), r.ue()
		r.u(1)
		if r.u(1) == 1 { // scaling lists
			n := 8
			if s.chroma == 3 {
				n = 12
			}
			for i := 0; i < n; i++ {
				if r.u(1) == 0 {
					continue
				}
				size := 16
				if i >= 6 {
					size = 64
				}
				last, next := int32(8), int32(8)
				for j := 0; j < size && !r.bad; j++ {
					if next != 0 {
						next = (last + r.se() + 256) % 256
					}
					if next != 0 {
						last = next
					}
				}
			}
		}
	}
	r.ue() // log2_max_frame_num
	switch r.ue() {
	case 0:
		r.ue()
	case 1:
		r.u(1)
		r.se()
		r.se()
		for n := r.ue(); n > 0 && !r.bad; n-- {
			r.se()
		}
	}
	r.ue() // reference frames
	r.u(1)
	wide, tall := r.ue()+1, r.ue()+1
	progressive := r.u(1)
	if progressive == 0 {
		r.u(1)
	}
	r.u(1)
	fields := 2 - progressive
	s.width, s.height = wide*16, tall*16*fields
	if r.u(1) == 1 { // cropping
		cx, cy := uint32(1), fields
		if !separate && (s.chroma == 1 || s.chroma == 2) {
			cx = 2
		}
		if !separate && s.chroma == 1 {
			cy *= 2
		}
		s.width -= (r.ue() + r.ue()) * cx
		s.height -= (r.ue() + r.ue()) * cy
	}
	if r.bad || s.width == 0 || s.height == 0 || s.width > 16384 || s.height > 16384 {
		return s, errSPS
	}
	return s, nil
}

type bits struct {
	b   []byte
	pos int
	bad bool
}

func (r *bits) u(n int) (v uint32) {
	for ; n > 0; n-- {
		if r.pos >= len(r.b)*8 {
			r.bad = true
			return 0
		}
		v = v<<1 | uint32(r.b[r.pos/8]>>(7-r.pos%8)&1)
		r.pos++
	}
	return v
}

func (r *bits) ue() uint32 {
	n := 0
	for r.u(1) == 0 {
		if n++; r.bad || n > 31 {
			r.bad = true
			return 0
		}
	}
	return 1<<n - 1 + r.u(n)
}

func (r *bits) se() int32 {
	v := r.ue()
	if v&1 == 1 {
		return int32(v/2 + 1)
	}
	return -int32(v / 2)
}
