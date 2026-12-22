package vision

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"clipvault/internal/ffmpeg"
)

// Clip is a recording waiting to be looked at.
type Clip struct {
	ID      int64
	Path    string
	ModTime time.Time
}

// Queue is where clips come from and results go.
type Queue interface {
	NextUnseen(ctx context.Context) (Clip, bool, error) // newest first
	SaveSeen(ctx context.Context, c Clip, r Result) error
	SaveUnseeable(ctx context.Context, c Clip) error
}

// Worker looks at clips one at a time. Each is analysed in a separate process, so it can
// run at low priority, and trouble with one clip can't take the recorder or web page down.
type Worker struct {
	Queue   Queue
	Command func(ctx context.Context, path string) *exec.Cmd                        // `clipvault analyze <path>`
	Local   func(ctx context.Context, c Clip) (path string, done func(), err error) // puts a clip in a file, if it isn't one
	Done    func(id int64)
	Log     *slog.Logger
}

// Self runs this same program's analyze command.
func Self(ffmpegPath string, fps float64, threads int) func(context.Context, string) *exec.Cmd {
	return func(ctx context.Context, path string) *exec.Cmd {
		exe, err := os.Executable()
		if err != nil {
			exe = os.Args[0]
		}
		cmd := exec.CommandContext(ctx, exe, "analyze", path)
		cmd.Env = append(os.Environ(), ffmpeg.Env+"="+ffmpegPath, "CLIPVAULT_VISION_FPS="+strconv.FormatFloat(fps, 'g', -1, 64), "CLIPVAULT_VISION_THREADS="+strconv.Itoa(threads))
		return cmd
	}
}

// Run works through the queue until ctx ends. A value on wake means there may be new clips.
func (w *Worker) Run(ctx context.Context, wake <-chan struct{}) {
	for ctx.Err() == nil {
		c, ok, err := w.Queue.NextUnseen(ctx)
		if err != nil && ctx.Err() == nil {
			w.Log.Warn("vision queue", "err", err)
		}
		if err != nil || !ok {
			select {
			case <-ctx.Done():
			case <-wake:
			case <-time.After(time.Minute):
			}
			continue
		}
		start := time.Now()
		r, err := w.fetch(ctx, c)
		if ctx.Err() != nil {
			return // still unseen, so it is picked up at the next start
		}
		if err != nil {
			w.Log.Warn("could not analyse clip", "path", c.Path, "err", err)
			err = w.Queue.SaveUnseeable(ctx, c)
		} else {
			w.Log.Info("analysed clip", "path", c.Path, "people", r.People, "faces", r.Faces(), "took", time.Since(start).Round(time.Second))
			err = w.Queue.SaveSeen(ctx, c, r)
		}
		if err != nil {
			w.Log.Error("saving analysis", "err", err)
			select { // don't spin on a full disk
			case <-ctx.Done():
			case <-time.After(time.Minute):
			}
			continue
		}
		w.Done(c.ID)
	}
}

func (w *Worker) fetch(ctx context.Context, c Clip) (Result, error) {
	if w.Local == nil {
		return w.look(ctx, c.Path)
	}
	path, done, err := w.Local(ctx, c)
	if err != nil {
		return Result{}, err
	}
	r, err := w.look(ctx, path)
	done()
	if err != nil && path == c.Path {
		if _, gone := os.Stat(path); gone == nil {
			return r, err
		}
		// It moved into the database just now: look there.
		if path, done, err = w.Local(ctx, c); err != nil {
			return r, err
		}
		defer done()
		return w.look(ctx, path)
	}
	return r, err
}

func (w *Worker) look(ctx context.Context, path string) (Result, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Hour)
	defer cancel()
	cmd := w.Command(ctx, path)
	var out, errs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errs
	cmd.WaitDelay = 5 * time.Second
	var r Result
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errs.String())
		if len(msg) > 500 {
			msg = msg[len(msg)-500:]
		}
		return r, fmt.Errorf("%w: %s", err, msg)
	}
	return r, json.Unmarshal(out.Bytes(), &r)
}
