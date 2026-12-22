package store

import (
	"context"
	"path/filepath"
	"testing"
)

// The one password from before there were users goes to the first admin, who stays signed in.
func TestOldPassword(t *testing.T) {
	ctx, file := context.Background(), filepath.Join(t.TempDir(), "a.db")
	s, err := Open(file)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`DROP TABLE users; DROP TABLE sessions;
		CREATE TABLE sessions (hash TEXT PRIMARY KEY, until INTEGER NOT NULL);
		INSERT INTO sessions VALUES ('phone', 9999999999); INSERT INTO settings VALUES ('password', 'old hash')`); err != nil {
		t.Fatal(err)
	}
	s.Close()
	for range 2 { // and starting again changes nothing
		if s, err = Open(file); err != nil {
			t.Fatal(err)
		}
		if u, _, err := s.Session(ctx, "phone"); err != nil || u.Name != FirstUser || u.Hash != "old hash" || !u.Admin {
			t.Errorf("%+v %v", u, err)
		}
		if v, _ := s.Setting(ctx, "password"); v != "" {
			t.Error("the old password is still there")
		}
		if u, err := s.Users(ctx); err != nil || len(u) != 1 {
			t.Error(u, err)
		}
		s.Close()
	}
}
