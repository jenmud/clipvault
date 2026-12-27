package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"clipvault/internal/nest"
	"clipvault/internal/recorder"
)

// Live sets up calls between a browser and a camera, and has the switch for recording. The recorder
// does this.
type Live interface {
	LiveCameras() []recorder.LiveCamera
	StartLive(ctx context.Context, camera, offer string) (answer, session string, err error)
	ExtendLive(ctx context.Context, camera, session string) (string, error)
	StopLive(ctx context.Context, camera, session string) error
	SetRecording(on bool)
}

func (s *Server) liveCameras() []recorder.LiveCamera {
	if s.Live == nil {
		return nil
	}
	return s.Live.LiveCameras()
}

// recording switches ClipVault's own recording on or off, and remembers it. Open pages, this one
// included, show it through the broker.
func (s *Server) recording(w http.ResponseWriter, r *http.Request) {
	if s.Live == nil {
		http.Error(w, "no cameras are set up", http.StatusNotFound)
		return
	}
	on := r.URL.Query().Get("on")
	if on != "0" && on != "1" {
		http.Error(w, "on has to be 0 or 1", http.StatusBadRequest)
		return
	}
	if err := s.store.SetSetting(r.Context(), recorder.Setting, on); err != nil {
		s.fail(w, err)
		return
	}
	s.Live.SetRecording(on == "1")
	s.log.Info("recording switched", "on", on == "1", "by", s.user(r.Context()).Name)
	w.WriteHeader(http.StatusNoContent)
}

type liveRequest struct {
	Offer   string `json:"offer"`
	Session string `json:"session"`
}

// liveCall wraps the three steps of a live session. The page keeps the session's id, so nothing is
// left behind here when a browser vanishes: Google ends a session that isn't extended.
func (s *Server) liveCall(do func(ctx context.Context, camera string, in liveRequest) (map[string]string, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.Live == nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": recorder.ErrNoCamera.Error()})
			return
		}
		var in liveRequest
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in); err != nil || in.Offer == "" && in.Session == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "unreadable request"})
			return
		}
		out, err := do(r.Context(), r.PathValue("camera"), in)
		if err != nil {
			code := http.StatusBadGateway
			var ae *nest.APIError
			switch {
			case errors.Is(err, recorder.ErrNoCamera):
				code = http.StatusNotFound
			case errors.As(err, &ae) && ae.Code == http.StatusTooManyRequests:
				code = http.StatusTooManyRequests
				err = errors.New("Google is getting too many requests for this camera. Wait a minute, then try again.")
			}
			s.log.Warn("live view", "camera", r.PathValue("camera"), "err", err)
			writeJSON(w, code, map[string]string{"error": err.Error()})
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, out)
	}
}

func (s *Server) liveStart(ctx context.Context, camera string, in liveRequest) (map[string]string, error) {
	answer, session, err := s.Live.StartLive(ctx, camera, in.Offer)
	return map[string]string{"answer": answer, "session": session}, err
}

func (s *Server) liveExtend(ctx context.Context, camera string, in liveRequest) (map[string]string, error) {
	session, err := s.Live.ExtendLive(ctx, camera, in.Session)
	return map[string]string{"session": session}, err
}

func (s *Server) liveStop(ctx context.Context, camera string, in liveRequest) (map[string]string, error) {
	// The page may be closing, and its connection with it.
	return map[string]string{}, s.Live.StopLive(context.WithoutCancel(ctx), camera, in.Session)
}
