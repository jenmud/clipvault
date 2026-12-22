// Package ffmpeg finds the ffmpeg program: the copy packed inside ClipVault, or the system's.
package ffmpeg

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
)

// Env names a particular ffmpeg to use instead.
const Env = "CLIPVAULT_FFMPEG"

// Find returns the path to run, or "" if there is no ffmpeg. The packed copy has to be a file
// to be run, so it is written to dir once.
func Find(dir string) (string, error) {
	if p := os.Getenv(Env); p != "" {
		return exec.LookPath(p)
	}
	if len(packed) == 0 {
		p, err := exec.LookPath("ffmpeg")
		if err != nil {
			return "", nil
		}
		return p, nil
	}
	return unpack(packed, dir)
}

// Packed reports whether this program carries its own ffmpeg.
func Packed() bool { return len(packed) > 0 }

func unpack(gz []byte, dir string) (string, error) {
	sum := sha256.Sum256(gz)
	name := "ffmpeg-" + hex.EncodeToString(sum[:6])
	path := filepath.Join(dir, name)
	if st, err := os.Stat(path); err == nil && st.Mode()&0o100 != 0 {
		return path, nil // written completely, or it would not have this name
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(dir, name+".*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	r, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		return "", fmt.Errorf("packed ffmpeg: %w", err)
	}
	if _, err := io.Copy(tmp, r); err != nil {
		return "", fmt.Errorf("unpacking ffmpeg: %w", err)
	}
	if err := tmp.Chmod(0o755); err != nil {
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	old, _ := filepath.Glob(filepath.Join(dir, "ffmpeg-????????????"))
	if err := os.Rename(tmp.Name(), path); err != nil {
		return "", err
	}
	for _, o := range old { // copies left by earlier versions
		if o != path {
			os.Remove(o)
		}
	}
	return path, nil
}
