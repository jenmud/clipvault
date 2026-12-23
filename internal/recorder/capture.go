package recorder

import (
	"bytes"
	"context"
	"errors"
	"os"
	"slices"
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

// shortStart is how long the start of a recording may be and still be replaced when the picture
// size changes. Nest cameras send a small picture for up to about five seconds, sometimes switching
// back once, and those scraps would otherwise become clips of their own. After that everything is
// kept, however short. Lowered in tests.
var shortStart = 10 * time.Second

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

// span is when the first and last picture of a recording arrived.
type span struct{ start, end time.Time }

// capture writes the stream as fragmented MP4 until ctx ends, the stream drops or stalls, and
// returns the files. There is more than one if the picture size changed well into the recording.
// name gives the file for a clip that starts so long after the first. settled means that the
// camera is past its small start-up picture. An error means that something went wrong with the
// last file; those returned are still good.
func capture(ctx context.Context, s *nest.Stream, settled bool, name func(later time.Duration) string) (saved []string, span span, err error) {
	var (
		path  = name(0)
		short bool // path holds a short start, kept until something better replaces it
		file  *os.File
		out   *mp4.Writer
		werr  error // disk full, drive unplugged
		first time.Time
		start time.Time
		last  = time.Now()

		video  = rtpmedia.Reorder{MaxWait: lossWait}
		sound  = rtpmedia.Reorder{MaxWait: lossWait}
		frames = rtpmedia.H264{SPS: s.SPS, PPS: s.PPS}
		vclock = clock{rate: mp4.VideoRate}
		aclock clock
		sizes  sizeGate
		asked  bool // a keyframe has been requested for the current size
	)
	if s.Audio != nil {
		aclock.rate = s.Audio.Rate
	}
	begin := last
	underWay := func() bool { return settled || len(saved) > 0 }

	closeFile := func() error {
		err := out.Close()
		if err == nil {
			err = file.Sync()
		}
		err = errors.Join(err, file.Close())
		file, out = nil, nil
		return err
	}

	onFrame := func(at time.Time) func(rtpmedia.Frame) {
		return func(f rtpmedia.Frame) {
			if werr != nil {
				return
			}
			changed := sizes.see(f)
			if changed {
				asked = false
			}
			if changed && out != nil { // a file holds one size: go on in another
				length := last.Sub(start)
				if werr = closeFile(); werr != nil {
					return
				}
				if short = !underWay() && length < shortStart; !short {
					saved = append(saved, path)
				}
				begin = at
			}
			if out == nil { // wait for a keyframe of a size that has settled
				if !f.Key {
					if sizes.ready() && !asked { // do not wait for the camera's next keyframe
						asked = true
						s.RequestKeyframe()
					}
					return
				}
				if !sizes.ready() && !underWay() { // once under way, waiting would leave a gap
					return
				}
				if first.IsZero() {
					first = at
				} else if !short {
					later := at.Sub(first)
					for path = name(later); slices.Contains(saved, path); path = name(later) {
						later += time.Second // names only go down to the second
					}
				}
				if file, werr = os.Create(path); werr != nil { // replaces a short start
					return
				}
				short = false
				vclock, aclock = clock{rate: vclock.rate}, clock{rate: aclock.rate}
				out = mp4.NewWriter(file, f.SPS, f.PPS, s.Audio)
				start = at
				if len(saved) == 0 {
					span.start = at
				}
			}
			last, span.end = at, at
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
	for werr == nil {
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
			if len(s.Packets) > 0 {
				continue // still catching up with older pictures, whose times are in the past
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
	for werr == nil { // what arrived before the end
		select {
		case p := <-s.Packets:
			take(p)
			continue
		default:
		}
		break
	}
	switch {
	case file != nil:
		if err := closeFile(); werr == nil {
			werr = err
		}
		if werr == nil {
			saved = append(saved, path)
		}
	case short && werr == nil: // the new size never came: better than nothing
		saved = append(saved, path)
	case len(saved) == 0:
		return nil, span, errors.Join(werr, ended)
	}
	return saved, span, werr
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
