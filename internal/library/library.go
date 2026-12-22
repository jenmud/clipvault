// Package library tells a recordings folder that is really there from the empty mount point left
// behind when its drive is unplugged. Without that, every clip would look deleted.
package library

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// Marker is a small file kept in the recordings folder. If it is gone, so is the drive.
const Marker = ".clipvault"

type Folder struct {
	Path  string
	known func() ([]string, error) // some clips that should be on disk
	// Unused, if set, says that no clip needs the folder.
	Unused func() bool
}

// New guards the folder at path. known returns the paths of a few recent clips.
func New(path string, known func() ([]string, error)) *Folder {
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	return &Folder{Path: path, known: known}
}

// Check returns nil when the folder is there and is the right one.
func (f *Folder) Check() error {
	if f.Unused != nil && f.Unused() {
		return nil
	}
	st, err := os.Stat(f.Path)
	if err != nil || !st.IsDir() {
		return fmt.Errorf("the recordings folder %s is missing: is the drive connected?", f.Path)
	}
	marker := filepath.Join(f.Path, Marker)
	if _, err := os.Stat(marker); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("the recordings folder can't be read: %w", err)
	}
	// No marker: either the first run here, or this isn't the folder it was.
	paths, err := f.known()
	if err != nil {
		return err
	}
	found := len(paths) == 0
	for _, p := range paths {
		if _, err := os.Stat(p); err == nil {
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("none of the known clips are in %s: is the drive connected? If you emptied it on purpose, run: touch %s", f.Path, marker)
	}
	// Failing to write is fine for a read-only folder: the clips themselves vouch for it.
	_ = os.WriteFile(marker, []byte("ClipVault uses this file to tell whether the recordings drive is connected.\n"), 0o644)
	return nil
}

// Free returns the bytes still available at path.
func Free(path string) (int64, error) {
	var s syscall.Statfs_t
	if err := syscall.Statfs(path, &s); err != nil {
		return 0, err
	}
	return int64(uint64(s.Bavail) * uint64(s.Bsize)), nil
}
