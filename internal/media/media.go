// Package media probes durations and renders thumbnails with ffmpeg.
package media

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type Tools struct {
	ffmpeg   string
	thumbDir string
	sem      chan struct{}
}

// New prepares the tools. Without ffmpeg (an empty path) their features are off.
func New(thumbDir, ffmpeg string) (*Tools, error) {
	if err := os.MkdirAll(thumbDir, 0o755); err != nil {
		return nil, err
	}
	return &Tools{thumbDir: thumbDir, ffmpeg: ffmpeg, sem: make(chan struct{}, 2)}, nil
}

func (t *Tools) HasFFmpeg() bool { return t.ffmpeg != "" }

var durationRe = regexp.MustCompile(`Duration: (\d+):(\d\d):(\d\d(?:\.\d+)?)`)

// Duration returns the clip length, or 0 if unknown.
func (t *Tools) Duration(ctx context.Context, path string) time.Duration {
	if t.ffmpeg == "" {
		return 0
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	// Asked for no output, ffmpeg describes the file and exits with an error.
	out, _ := exec.CommandContext(ctx, t.ffmpeg, "-nostdin", "-hide_banner", "-i", path).CombinedOutput()
	m := durationRe.FindSubmatch(out)
	if m == nil {
		return 0
	}
	h, _ := strconv.Atoi(string(m[1]))
	min, _ := strconv.Atoi(string(m[2]))
	secs, _ := strconv.ParseFloat(string(m[3]), 64)
	return time.Duration(h)*time.Hour + time.Duration(min)*time.Minute + time.Duration(secs*float64(time.Second))
}

// ErrNoFFmpeg means there is no ffmpeg to use.
var ErrNoFFmpeg = errors.New("ffmpeg not found")

// Remux rewrites a recording as an ordinary seekable MP4. Video is copied untouched; audio
// becomes AAC, which every browser and phone plays.
func (t *Tools) Remux(ctx context.Context, in, out string) error {
	if t.ffmpeg == "" {
		return ErrNoFFmpeg
	}
	b, err := exec.CommandContext(ctx, t.ffmpeg, "-hide_banner", "-loglevel", "error", "-y", "-i", in,
		"-map", "0:v:0", "-map", "0:a:0?", "-c:v", "copy", "-c:a", "aac", "-b:a", "96k",
		"-movflags", "+faststart", "-f", "mp4", out).CombinedOutput()
	if err != nil {
		return fmt.Errorf("ffmpeg: %w: %s", err, strings.TrimSpace(string(b)))
	}
	return nil
}

// ThumbPath is where the thumbnail for a clip lives.
func (t *Tools) ThumbPath(clipPath string) string {
	h := sha1.Sum([]byte(clipPath))
	return filepath.Join(t.thumbDir, hex.EncodeToString(h[:])+".jpg")
}

// Thumbnail renders a 480px-wide JPEG and returns its path ("" on failure).
func (t *Tools) Thumbnail(ctx context.Context, clipPath string, dur time.Duration) string {
	if t.ffmpeg == "" {
		return ""
	}
	out := t.ThumbPath(clipPath)
	if st, err := os.Stat(out); err == nil && st.Size() > 0 {
		return out
	}
	select {
	case t.sem <- struct{}{}:
		defer func() { <-t.sem }()
	case <-ctx.Done():
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	seek := "1"
	if dur > 0 && dur < 2*time.Second {
		seek = "0"
	}
	tmp := out + ".tmp.jpg"
	cmd := exec.CommandContext(ctx, t.ffmpeg, "-hide_banner", "-loglevel", "error", "-y",
		"-ss", seek, "-i", clipPath, "-frames:v", "1", "-vf", "scale=480:-2", "-q:v", "5", tmp)
	if err := cmd.Run(); err != nil {
		os.Remove(tmp)
		return ""
	}
	if err := os.Rename(tmp, out); err != nil {
		return ""
	}
	return out
}
