// Package rtpmedia turns the RTP packets of a live stream into whole frames.
package rtpmedia

import (
	"encoding/binary"
	"time"

	"github.com/pion/rtp"
)

// ---------- putting packets in order ----------

// Reorder hands packets on in sequence. WebRTC runs over UDP, so packets arrive swapped, twice,
// or late because they were lost and sent again.
type Reorder struct {
	MaxWait time.Duration // how long to hold later packets back for a missing one

	next    uint16
	started bool
	held    map[uint16]*rtp.Packet
	since   time.Time // when the current gap was noticed
}

// Push calls emit for every packet that is ready. gap is true when packets before it are lost for good.
func (r *Reorder) Push(p *rtp.Packet, now time.Time, emit func(p *rtp.Packet, gap bool)) {
	if !r.started {
		r.started, r.next, r.held = true, p.SequenceNumber, map[uint16]*rtp.Packet{}
	}
	if int16(p.SequenceNumber-r.next) < 0 {
		return // already handled, or given up on
	}
	if len(r.held) == 0 {
		r.since = now
	}
	r.held[p.SequenceNumber] = p
	r.drain(false, now, emit)
	if len(r.held) > 0 && (now.Sub(r.since) > r.MaxWait || len(r.held) > 2048) {
		first := p.SequenceNumber
		for s := range r.held {
			if int16(s-first) < 0 {
				first = s
			}
		}
		r.next = first
		r.drain(true, now, emit)
	}
}

func (r *Reorder) drain(gap bool, now time.Time, emit func(*rtp.Packet, bool)) {
	for p := r.held[r.next]; p != nil; p = r.held[r.next] {
		delete(r.held, r.next)
		r.next++
		r.since = now
		emit(p, gap)
		gap = false
	}
}

// ---------- H.264 (RFC 6184) ----------

const (
	nalIDR    = 5
	nalSPS    = 7
	nalPPS    = 8
	nalAUD    = 9
	nalFiller = 12
	nalSTAPA  = 24
	nalFUA    = 28
)

// Frame is one picture, as length-prefixed NAL units the way MP4 stores them.
type Frame struct {
	Time     uint32 // RTP timestamp, 90 kHz
	Key      bool
	Data     []byte
	SPS, PPS []byte // the parameter sets this picture uses; the camera can change them
}

// H264 assembles frames. After a loss it stays silent until the next keyframe: the frames in
// between refer to pictures that never arrived and would only show as smears.
type H264 struct {
	SPS, PPS []byte // latest parameter sets, from the stream or set beforehand

	time    uint32
	open    bool // a frame is being collected
	bad     bool // it has a hole in it
	synced  bool // a keyframe has been seen since the last loss
	key     bool
	picture bool
	data    []byte
	fu      []byte
}

// NeedsKeyframe reports whether frames are being held back until the next keyframe.
func (h *H264) NeedsKeyframe() bool { return !h.synced }

// Push takes packets in order and calls emit for each finished frame.
func (h *H264) Push(p *rtp.Packet, gap bool, emit func(Frame)) {
	if gap {
		h.synced = false
		h.open = false
	}
	if len(p.Payload) == 0 {
		return // padding sent to probe the connection
	}
	if h.open && p.Timestamp != h.time {
		h.finish(emit) // the sender didn't mark the last packet
	}
	if !h.open {
		h.open, h.time = true, p.Timestamp
		h.bad = gap // the lost packets may belong to this frame
		h.key, h.picture, h.data, h.fu = false, false, nil, nil
	}
	h.unpack(p.Payload)
	if p.Marker {
		h.finish(emit)
	}
}

func (h *H264) unpack(b []byte) {
	switch t := b[0] & 0x1f; {
	case t > 0 && t < nalSTAPA:
		h.nal(b)
	case t == nalSTAPA:
		for b = b[1:]; len(b) > 2; {
			n := int(binary.BigEndian.Uint16(b))
			if b = b[2:]; n == 0 || n > len(b) {
				h.bad = true
				return
			}
			h.nal(b[:n])
			b = b[n:]
		}
	case t == nalFUA && len(b) > 2:
		if b[1]&0x80 != 0 { // first piece
			h.fu = []byte{b[0]&0xe0 | b[1]&0x1f}
		} else if h.fu == nil {
			h.bad = true
			return
		}
		h.fu = append(h.fu, b[2:]...)
		if b[1]&0x40 != 0 { // last piece
			h.nal(h.fu)
			h.fu = nil
		}
	default:
		h.bad = true
	}
}

func (h *H264) nal(n []byte) {
	switch t := n[0] & 0x1f; t {
	case nalAUD, nalFiller:
		return
	case nalSPS:
		h.SPS = append([]byte(nil), n...)
	case nalPPS:
		h.PPS = append([]byte(nil), n...)
	default:
		h.key = h.key || t == nalIDR
		h.picture = h.picture || (t >= 1 && t <= nalIDR)
	}
	h.data = binary.BigEndian.AppendUint32(h.data, uint32(len(n)))
	h.data = append(h.data, n...)
}

func (h *H264) finish(emit func(Frame)) {
	h.open = false
	if h.bad || h.fu != nil {
		h.synced = false
		return
	}
	if !h.picture {
		return // parameter sets on their own
	}
	if h.key && h.SPS != nil && h.PPS != nil {
		h.synced = true
	}
	if h.synced {
		emit(Frame{Time: h.time, Key: h.key, Data: h.data, SPS: h.SPS, PPS: h.PPS})
	}
}

// ---------- AAC (RFC 3640, AAC-hbr) ----------

// AAC splits a packet into its audio frames of 1024 samples each.
func AAC(p *rtp.Packet, emit func(time uint32, data []byte)) {
	b := p.Payload
	if len(b) < 2 {
		return
	}
	n := int(binary.BigEndian.Uint16(b)+7) / 8 // size of the headers, given in bits
	if b = b[2:]; n > len(b) {
		return
	}
	heads, units := b[:n], b[n:]
	for t := p.Timestamp; len(heads) >= 2; t += 1024 {
		size := int(binary.BigEndian.Uint16(heads) >> 3)
		if size == 0 || size > len(units) {
			return
		}
		emit(t, units[:size])
		heads, units = heads[2:], units[size:]
	}
}
