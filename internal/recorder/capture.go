package recorder

import (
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
)

// capture writes the stream to path as fragmented MP4 until ctx ends, the stream drops or
// stalls. An error means nothing usable was saved.
func capture(ctx context.Context, s *nest.Stream, path string) error {
	var (
		file  *os.File
		out   *mp4.Writer
		werr  error // disk full, drive unplugged
		start time.Time
		last  = time.Now()

		video  = rtpmedia.Reorder{MaxWait: lossWait}
		sound  = rtpmedia.Reorder{MaxWait: lossWait}
		frames = rtpmedia.H264{SPS: s.SPS, PPS: s.PPS}
		vclock = clock{rate: mp4.VideoRate}
		aclock clock
	)
	if s.Audio != nil {
		aclock.rate = s.Audio.Rate
	}
	begin := last

	onFrame := func(at time.Time) func(rtpmedia.Frame) {
		return func(f rtpmedia.Frame) {
			if werr != nil {
				return
			}
			if out == nil { // the first frame is always a keyframe
				if file, werr = os.Create(path); werr != nil {
					return
				}
				out = mp4.NewWriter(file, frames.SPS, frames.PPS, s.Audio)
				start = at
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
