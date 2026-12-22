// Package mp4 writes H.264 video with Opus or AAC sound as fragmented MP4. A fragment goes out
// about every second, so a recording that is cut off still plays up to its last second.
package mp4

import (
	"encoding/binary"
	"errors"
	"io"
)

const VideoRate = 90000

// Audio describes the sound track.
type Audio struct {
	Opus     bool // otherwise AAC
	Rate     uint32
	Channels uint16
	Config   []byte // AAC AudioSpecificConfig
}

type sample struct {
	at   uint64
	key  bool
	data []byte
}

type track struct {
	id      uint32
	queue   []sample
	lastDur uint32
}

// Writer builds the file. It is not safe for concurrent use.
type Writer struct {
	w            io.Writer
	sps, pps     []byte
	audio        *Audio
	video, sound track
	started      bool
	seq          uint32
}

// NewWriter starts a file. audio may be nil. Nothing is written until the first fragment, so an
// audio track that stays silent until then is left out rather than declared and never filled.
func NewWriter(w io.Writer, sps, pps []byte, audio *Audio) *Writer {
	return &Writer{w: w, sps: sps, pps: pps, audio: audio, video: track{id: 1}, sound: track{id: 2}}
}

// Video adds a frame at a time in 1/90000 s. Every file starts with a keyframe.
func (w *Writer) Video(at uint64, key bool, data []byte) error {
	if q := w.video.queue; len(q) > 0 && (key || at-min(at, q[0].at) >= VideoRate) {
		w.video.add(sample{at, key, data})
		return w.flush(false)
	}
	w.video.add(sample{at, key, data})
	return nil
}

// Sound adds an audio frame at a time in audio samples.
func (w *Writer) Sound(at uint64, data []byte) {
	if w.audio != nil {
		w.sound.add(sample{at, true, data})
	}
}

// Close writes what is left. It does not close the underlying writer.
func (w *Writer) Close() error {
	if len(w.video.queue) == 0 && !w.started {
		return errors.New("mp4: no video")
	}
	return w.flush(true)
}

func (t *track) add(s sample) {
	if n := len(t.queue); n > 0 && s.at <= t.queue[n-1].at {
		s.at = t.queue[n-1].at + 1 // time never runs backwards
	}
	t.queue = append(t.queue, s)
}

// take removes the samples whose length is known: all but the newest, unless the file is ending.
func (t *track) take(all bool) (out []sample, durs []uint32) {
	n := len(t.queue)
	if !all {
		n--
	}
	for i := 0; i < n; i++ {
		if i+1 < len(t.queue) {
			t.lastDur = uint32(t.queue[i+1].at - t.queue[i].at)
		} else if t.lastDur == 0 {
			t.lastDur = 1
		}
		durs = append(durs, t.lastDur)
	}
	if n > 0 {
		out = t.queue[:n]
		t.queue = append([]sample(nil), t.queue[n:]...)
	}
	return out, durs
}

func (w *Writer) flush(all bool) error {
	if !w.started {
		if len(w.sound.queue) == 0 {
			w.audio = nil
		}
		h, err := w.header()
		if err != nil {
			return err
		}
		if _, err := w.w.Write(h); err != nil {
			return err
		}
		w.started = true
	}
	type part struct {
		id   uint32
		s    []sample
		durs []uint32
	}
	var parts []part
	for _, t := range []*track{&w.video, &w.sound} {
		if s, d := t.take(all); len(s) > 0 {
			parts = append(parts, part{t.id, s, d})
		}
	}
	if len(parts) == 0 {
		return nil
	}
	w.seq++
	var fix []int // where each run's data offset goes, once the size of moof is known
	moof := box("moof", func(b *buf) {
		b.full("mfhd", 0, 0, func(b *buf) { b.u32(w.seq) })
		for _, p := range parts {
			b.box("traf", func(b *buf) {
				b.full("tfhd", 0, 0x020000, func(b *buf) { b.u32(p.id) }) // offsets count from moof
				b.full("tfdt", 1, 0, func(b *buf) { b.u64(p.s[0].at) })
				b.full("trun", 0, 0x000701, func(b *buf) {
					b.u32(uint32(len(p.s)))
					fix = append(fix, len(*b))
					b.u32(0)
					for i, s := range p.s {
						b.u32(p.durs[i])
						b.u32(uint32(len(s.data)))
						if s.key {
							b.u32(0x02000000) // depends on nothing
						} else {
							b.u32(0x01010000) // depends on others, not a sync point
						}
					}
				})
			})
		}
	})
	var data []byte
	for i, p := range parts {
		binary.BigEndian.PutUint32(moof[fix[i]:], uint32(len(moof)+8+len(data)))
		for _, s := range p.s {
			data = append(data, s.data...)
		}
	}
	out := binary.BigEndian.AppendUint32(moof, uint32(8+len(data)))
	out = append(append(out, "mdat"...), data...)
	_, err := w.w.Write(out)
	return err
}

// ---------- file header ----------

func (w *Writer) header() ([]byte, error) {
	sps, err := parseSPS(w.sps)
	if err != nil {
		return nil, err
	}
	out := box("ftyp", func(b *buf) { b.str("iso5"); b.u32(512); b.str("iso5iso6mp41") })
	matrix := func(b *buf) {
		for _, v := range []uint32{0x10000, 0, 0, 0, 0x10000, 0, 0, 0, 0x40000000} {
			b.u32(v)
		}
	}
	trak := func(b *buf, id, rate, width, height uint32, handler string, media, entry func(*buf)) {
		b.box("trak", func(b *buf) {
			b.full("tkhd", 0, 3, func(b *buf) {
				b.zero(8)
				b.u32(id)
				b.zero(20)
				if handler == "soun" {
					b.u32(0x01000000) // full volume
				} else {
					b.u32(0)
				}
				matrix(b)
				b.u32(width << 16)
				b.u32(height << 16)
			})
			b.box("mdia", func(b *buf) {
				b.full("mdhd", 0, 0, func(b *buf) { b.zero(8); b.u32(rate); b.u32(0); b.u32(0x55c40000) }) // language: undetermined
				b.full("hdlr", 0, 0, func(b *buf) { b.u32(0); b.str(handler); b.zero(13) })
				b.box("minf", func(b *buf) {
					media(b)
					b.box("dinf", func(b *buf) {
						b.full("dref", 0, 0, func(b *buf) { b.u32(1); b.full("url ", 0, 1, func(*buf) {}) })
					})
					b.box("stbl", func(b *buf) {
						b.full("stsd", 0, 0, func(b *buf) { b.u32(1); entry(b) })
						b.full("stts", 0, 0, func(b *buf) { b.u32(0) })
						b.full("stsc", 0, 0, func(b *buf) { b.u32(0) })
						b.full("stsz", 0, 0, func(b *buf) { b.zero(8) })
						b.full("stco", 0, 0, func(b *buf) { b.u32(0) })
					})
				})
			})
		})
	}
	return append(out, box("moov", func(b *buf) {
		b.full("mvhd", 0, 0, func(b *buf) {
			b.zero(8)
			b.u32(1000)
			b.u32(0)
			b.u32(0x10000)
			b.u16(0x100)
			b.zero(10)
			matrix(b)
			b.zero(24)
			b.u32(3) // next track id
		})
		trak(b, 1, VideoRate, sps.width, sps.height, "vide",
			func(b *buf) { b.full("vmhd", 0, 1, func(b *buf) { b.zero(8) }) },
			func(b *buf) { w.videoEntry(b, sps) })
		if w.audio != nil {
			trak(b, 2, w.audio.Rate, 0, 0, "soun",
				func(b *buf) { b.full("smhd", 0, 0, func(b *buf) { b.zero(4) }) }, w.audioEntry)
		}
		b.box("mvex", func(b *buf) {
			for id := uint32(1); id == 1 || (id == 2 && w.audio != nil); id++ {
				b.full("trex", 0, 0, func(b *buf) { b.u32(id); b.u32(1); b.zero(12) })
			}
		})
	})...), nil
}

func (w *Writer) videoEntry(b *buf, sps spsInfo) {
	b.box("avc1", func(b *buf) {
		b.zero(6)
		b.u16(1)
		b.zero(16)
		b.u16(uint16(sps.width))
		b.u16(uint16(sps.height))
		b.u32(0x480000)
		b.u32(0x480000)
		b.u32(0)
		b.u16(1)
		b.zero(32)
		b.u16(24)
		b.u16(0xffff)
		b.box("avcC", func(b *buf) {
			b.raw(1, w.sps[1], w.sps[2], w.sps[3], 0xff, 0xe1)
			b.u16(uint16(len(w.sps)))
			b.raw(w.sps...)
			b.raw(1)
			b.u16(uint16(len(w.pps)))
			b.raw(w.pps...)
			if sps.high {
				b.raw(0xfc|byte(sps.chroma), 0xf8|byte(sps.lumaDepth), 0xf8|byte(sps.chromaDepth), 0)
			}
		})
	})
}

func (w *Writer) audioEntry(b *buf) {
	name := "mp4a"
	if w.audio.Opus {
		name = "Opus"
	}
	b.box(name, func(b *buf) {
		b.zero(6)
		b.u16(1)
		b.zero(8)
		b.u16(w.audio.Channels)
		b.u16(16)
		b.zero(4)
		b.u32(w.audio.Rate << 16)
		if w.audio.Opus {
			b.box("dOps", func(b *buf) {
				b.raw(0, byte(w.audio.Channels))
				b.u16(0) // nothing to skip: we join mid-stream
				b.u32(w.audio.Rate)
				b.zero(3)
			})
			return
		}
		b.full("esds", 0, 0, func(b *buf) {
			n := byte(len(w.audio.Config))
			b.raw(3, 23+n, 0, 0, 0)             // elementary stream
			b.raw(4, 15+n, 0x40, 0x15, 0, 0, 0) // AAC audio
			b.zero(8)                           // bitrates unknown
			b.raw(append([]byte{5, n}, w.audio.Config...)...)
			b.raw(6, 1, 2)
		})
	})
}

// ---------- boxes ----------

type buf []byte

func box(name string, body func(*buf)) []byte {
	var b buf
	b.box(name, body)
	return b
}

func (b *buf) box(name string, body func(*buf)) {
	at := len(*b)
	b.u32(0)
	b.str(name)
	body(b)
	binary.BigEndian.PutUint32((*b)[at:], uint32(len(*b)-at))
}

func (b *buf) full(name string, version byte, flags uint32, body func(*buf)) {
	b.box(name, func(b *buf) { b.u32(uint32(version)<<24 | flags); body(b) })
}

func (b *buf) raw(v ...byte) { *b = append(*b, v...) }
func (b *buf) str(s string)  { *b = append(*b, s...) }
func (b *buf) zero(n int)    { *b = append(*b, make([]byte, n)...) }
func (b *buf) u16(v uint16)  { *b = binary.BigEndian.AppendUint16(*b, v) }
func (b *buf) u32(v uint32)  { *b = binary.BigEndian.AppendUint32(*b, v) }
func (b *buf) u64(v uint64)  { *b = binary.BigEndian.AppendUint64(*b, v) }
