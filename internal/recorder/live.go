package recorder

import (
	"context"
	"errors"
	"sort"

	"clipvault/internal/nest"
)

// ErrNoCamera means Google doesn't list the camera, or that it can't be watched in a browser.
var ErrNoCamera = errors.New("this camera can't be watched live")

// LiveCamera is a camera as the page lists it.
type LiveCamera struct {
	Key  string // its folder
	Name string
	OK   bool // false for older cameras, whose streams browsers can't play
}

// LiveCameras lists the cameras by name.
func (r *Recorder) LiveCameras() []LiveCamera {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []LiveCamera
	for _, c := range r.cams {
		out = append(out, LiveCamera{Key: c.dir, Name: c.Name, OK: c.WebRTC})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].Key < out[j].Key
	})
	return out
}

func (r *Recorder) live(key string) (nest.Camera, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.cams {
		if c.dir == key && c.WebRTC {
			return c.Camera, nil
		}
	}
	return nest.Camera{}, ErrNoCamera
}

// StartLive, ExtendLive and StopLive handle a browser's live session; see nest.StartLive.
// They are separate from recording: a clip can be recorded meanwhile.
func (r *Recorder) StartLive(ctx context.Context, key, offer string) (answer, session string, err error) {
	cam, err := r.live(key)
	if err != nil {
		return "", "", err
	}
	err = twice(ctx, func() (err error) {
		answer, session, err = r.nest.StartLive(ctx, cam, offer)
		return err
	})
	return answer, session, err
}

func (r *Recorder) ExtendLive(ctx context.Context, key, session string) (string, error) {
	cam, err := r.live(key)
	if err != nil {
		return "", err
	}
	return r.nest.ExtendLive(ctx, cam, session)
}

func (r *Recorder) StopLive(ctx context.Context, key, session string) error {
	cam, err := r.live(key)
	if err != nil {
		return err
	}
	return r.nest.StopLive(ctx, cam, session)
}
