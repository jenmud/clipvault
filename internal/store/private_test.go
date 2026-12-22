package store

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestDatabaseIsPrivate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	for i := range 3 { // new, reopened, and reopened after being readable by all
		s, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		if v, _ := s.Setting(context.Background(), "a"); i > 0 && v != "b" {
			t.Errorf("setting lost: %q", v)
		}
		if err := s.SetSetting(context.Background(), "a", "b"); err != nil {
			t.Fatal(err)
		}
		files, _ := filepath.Glob(path + "*")
		if len(files) < 2 {
			t.Error(files)
		}
		for _, f := range files {
			if st, _ := os.Stat(f); st.Mode().Perm() != 0o600 {
				t.Errorf("%s: %v", f, st.Mode())
			}
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		os.Chmod(path, 0o644)
	}
}
