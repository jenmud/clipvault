package recorder

import (
	"bytes"
	"context"
	"errors"
	"os"
	"time"

	"github.com/pion/rtp"

	"clipvault/internal/mp4"
	"clipvault/internal/nest"
	"clipvault/internal/rtpmedia"
)

const (
	firstPicture = 20 * time.Second       // give up if no video arrives
	stallAfter   = 15 * time.Second       // end the clip if the video stops
	lossWait     = 300 * time.Millisecond // time for a lost packet to be sent again
	settleTime   = 500 * time.Millisecond // a picture size must hold this long before a clip starts
)

// sizeGate follows the parameter sets of the pictures. The camera starts with a small picture
// and then switches to its full size, and a file can only hold one size: iPhones freeze when
// the size changes inside a clip.
type sizeGate struct {
	sps, pps []byte
	since    uint32 // RTP time the current size began, 90 kHz
	now      uint32 // RTP time of the latest picture
}

// see notes a picture and reports whether its size differs from the picture before.
func (g *sizeGate) see(f rtpmedia.Frame) bool {
	changed := !bytes.Equal(g.sps, f.SPS) || !bytes.Equal(g.pps, f.PPS)
	if changed {
		g.sps, g.pps, g.since = f.SPS, f.PPS, f.Time
	}
	g.now = f.Time
	return changed
}

// ready reports whether the current size has held long enough to start a clip with it.
// RTP time wraps around, so the difference is taken in uint32.
func (g *sizeGate) ready() bool {
	return g.now-g.since >= uint32(settleTime.Seconds()*mp4.VideoRate)
}

// capture writes the stream to path as fragmented MP4 until ctx ends, the stream drops or
// stalls. An error means nothing usable was saved.
func capture(ctx context.Context, s *nest.Stream, path string) error {
	var (
		file  *os.File
		out   *mp4.Writer
		werr  error // disk full, drive unplugged
		start time.Time
		last  = time.Now()

		video    = rtpmedia.Reorder{MaxWait: lossWait}
		sound    = rtpmedia.Reorder{MaxWait: lossWait}
		frames   = rtpmedia.H264{SPS: s.SPS, PPS: s.PPS}
		vclock   = clock{rate: mp4.VideoRate}
		aclock   clock
		sizes    sizeGate
		asked    bool // a keyframe has been requested for the current size
		switched bool // the picture size changed during the clip: it ends here
	)
	if s.Audio != nil {
		aclock.rate = s.Audio.Rate
	}
	begin := last

	onFrame := func(at time.Time) func(rtpmedia.Frame) {
		return func(f rtpmedia.Frame) {
			if werr != nil || switched {
				return
			}
			changed := sizes.see(f)
			if changed {
				asked = false
			}
			if out == nil { // wait for a keyframe of a size that has settled
				if !f.Key {
					if sizes.ready() && !asked { // do not wait for the camera's next keyframe
						asked = true
						s.RequestKeyframe()
					}
					return
				}
				if !sizes.ready() {
					return
				}
				if file, werr = os.Create(path); werr != nil {
					return
				}
				out = mp4.NewWriter(file, f.SPS, f.PPS, s.Audio)
				start = at
			} else if changed {
				switched = true // the next clip starts with the new size
				return
			}
			last = at
			werr = out.Video(vclock.at(f.Time, 0), f.Key, f.Data)
		}
	}
	take := func(p nest.Packet) {
		if !p.Sound {
			video.Push(p.RTP, p.At, func(q *rtp.Packet, gap bool) { frames.Push(q, gap, onFrame(p.At)) })
			return
		}
		sound.Push(p.RTP, p.At, func(q *rtp.Packet, _ bool) {
			if out == nil || s.Audio == nil || len(q.Payload) == 0 {
				return // sound from before the first picture
			}
			// The two tracks count time from unrelated numbers, so line them up by arrival.
			since := p.At.Sub(start)
			if s.Audio.Opus {
				out.Sound(aclock.at(q.Timestamp, since), q.Payload)
			} else {
				rtpmedia.AAC(q, func(t uint32, b []byte) { out.Sound(aclock.at(t, since), b) })
			}
		})
	}

	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	var ended error
loop:
	for werr == nil && !switched {
		select {
		case <-ctx.Done():
			ended = ctx.Err()
			break loop
		case <-s.Done():
			if ended = s.Err(); ended == nil {
				ended = errors.New("the camera ended the stream")
			}
			break loop
		case p := <-s.Packets:
			take(p)
		case now := <-tick.C:
			if frames.NeedsKeyframe() {
				s.RequestKeyframe()
			}
			if out == nil && now.Sub(begin) > firstPicture {
				ended = errors.New("no video arrived from the camera")
				break loop
			}
			if out != nil && now.Sub(last) > stallAfter {
				break loop
			}
		}
	}
	for werr == nil && !switched { // what arrived before the end
		select {
		case p := <-s.Packets:
			take(p)
			continue
		default:
		}
		break
	}
	if file == nil {
		return errors.Join(werr, ended)
	}
	defer file.Close()
	if werr == nil {
		werr = out.Close()
	}
	if werr == nil {
		werr = file.Sync()
	}
	return werr
}

// clock turns RTP timestamps, which start anywhere and wrap around, into time since the clip began.
type clock struct {
	rate    uint32
	started bool
	prev    uint32
	now     int64
}

func (c *clock) at(ts uint32, offset time.Duration) uint64 {
	if !c.started {
		c.started, c.now = true, int64(offset.Seconds()*float64(c.rate))
	} else {
		c.now += int64(int32(ts - c.prev))
	}
	c.prev = ts
	return uint64(max(c.now, 0))
}
