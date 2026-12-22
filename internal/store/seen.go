package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"clipvault/internal/vision"
)

// Seen is a summary of what was found in a clip.
type Seen struct {
	State                            int // one of the below
	People, Faces, Vehicles, Animals int
}

const (
	seenNot    = 0
	seenDone   = 1
	seenFailed = 2 // could not be read
	seenAgain  = 3 // done, but waiting for a better look; the old finds stay until then
)

func (s Seen) Done() bool { return s.State == seenDone || s.State == seenAgain }

// Waiting reports whether the clip is still to be searched, for the first time or again.
func (s Seen) Waiting() bool { return s.State == seenNot || s.State == seenAgain }

// Filter narrows the library to clips where something was found. The zero value shows everything.
type Filter string

const (
	Everything Filter = ""
	People     Filter = "people"
	Faces      Filter = "faces"
	Vehicles   Filter = "vehicles"
	Animals    Filter = "animals"
	Kept       Filter = "kept"
)

var Filters = []Filter{Everything, People, Faces, Vehicles, Animals, Kept}

// ParseFilter returns Everything for anything it doesn't know.
func ParseFilter(s string) Filter {
	for _, f := range Filters {
		if string(f) == s {
			return f
		}
	}
	return Everything
}

// where is safe to put in a query: it only ever yields one of a few fixed column names.
func (f Filter) where() string {
	if f = ParseFilter(string(f)); f == Everything {
		return "1"
	}
	return string(f) + " > 0"
}

func (f Filter) Matches(c Clip) bool {
	switch f {
	case People:
		return c.Seen.People > 0
	case Faces:
		return c.Seen.Faces > 0
	case Vehicles:
		return c.Seen.Vehicles > 0
	case Animals:
		return c.Seen.Animals > 0
	case Kept:
		return c.Kept
	}
	return true
}

// Track is a person or thing that was followed through a clip.
type Track struct {
	ID         int64
	Kind       vision.Kind
	Label      string
	Start, End time.Duration
	HasFace    bool
	FaceAt     time.Duration
	Points     json.RawMessage // [[seconds, x, y, width, height], ...]
}

const seenSchema = `
CREATE TABLE IF NOT EXISTS tracks (
	id       INTEGER PRIMARY KEY,
	clip_id  INTEGER NOT NULL,
	kind     TEXT    NOT NULL,
	label    TEXT    NOT NULL,
	score    REAL    NOT NULL,
	start_ms INTEGER NOT NULL,
	end_ms   INTEGER NOT NULL,
	points   TEXT    NOT NULL,
	face     BLOB,
	face_ms  INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS tracks_clip ON tracks(clip_id);
-- Faces must never outlive the clip they came from, however it is removed.
CREATE TRIGGER IF NOT EXISTS clip_gone AFTER DELETE ON clips BEGIN
	DELETE FROM tracks WHERE clip_id = old.id;
END;
CREATE TRIGGER IF NOT EXISTS clip_unseen AFTER UPDATE OF seen ON clips WHEN new.seen = 0 BEGIN
	DELETE FROM tracks WHERE clip_id = old.id;
END;
CREATE INDEX IF NOT EXISTS clips_seen ON clips(seen, recorded_at DESC);
`

func (s *Store) migrateSeen() error {
	for _, col := range []string{"seen", "people", "faces", "vehicles", "animals", "kept", "blob"} {
		var n int
		if err := s.db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('clips') WHERE name = ?`, col).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			if _, err := s.db.Exec(`ALTER TABLE clips ADD COLUMN ` + col + ` INTEGER NOT NULL DEFAULT 0`); err != nil {
				return err
			}
		}
	}
	if _, err := s.db.Exec(seenSchema + adminSchema + blobSchema + lastIDSchema); err != nil {
		return err
	}
	return s.migrateUsers()
}

// LookAgain queues every searched clip once more when the search has changed since last time.
func (s *Store) LookAgain(ctx context.Context, version string) (n int64, err error) {
	const key = "vision_version"
	if v, err := s.Setting(ctx, key); err != nil || v == version {
		return 0, err
	}
	res, err := s.db.ExecContext(ctx, `UPDATE clips SET seen = ? WHERE seen = ?`, seenAgain, seenDone)
	if err != nil {
		return 0, err
	}
	if n, err = res.RowsAffected(); err != nil {
		return 0, err
	}
	return n, s.SetSetting(ctx, key, version)
}

func (s *Store) NextUnseen(ctx context.Context) (vision.Clip, bool, error) {
	c, err := s.collect(ctx, `SELECT `+clipCols+` FROM clips WHERE seen IN (?, ?) ORDER BY seen, recorded_at DESC LIMIT 1`, seenNot, seenAgain)
	if err != nil || len(c) == 0 {
		return vision.Clip{}, false, err
	}
	return vision.Clip{ID: c[0].ID, Path: c[0].Path, ModTime: c[0].ModTime}, true, nil
}

func (s *Store) SaveUnseeable(ctx context.Context, c vision.Clip) error {
	_, err := s.db.ExecContext(ctx, `UPDATE clips SET seen = ? WHERE id = ? AND mod_time = ?`, seenFailed, c.ID, c.ModTime.UnixMilli())
	return err
}

// SaveSeen stores the result, unless the clip was deleted or replaced in the meantime.
func (s *Store) SaveSeen(ctx context.Context, c vision.Clip, r vision.Result) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE clips SET seen = ?, people = ?, faces = ?, vehicles = ?, animals = ? WHERE id = ? AND mod_time = ?`,
		seenDone, r.People, r.Faces(), r.Count(vision.Vehicle), r.Count(vision.Animal), c.ID, c.ModTime.UnixMilli())
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM tracks WHERE clip_id = ?`, c.ID); err != nil {
		return err
	}
	for _, t := range r.Tracks {
		if len(t.Points) == 0 {
			continue
		}
		pts, err := json.Marshal(t.Points)
		if err != nil {
			return err
		}
		var face any // NULL when there is none
		if len(t.Face) > 0 {
			face = t.Face
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO tracks (clip_id, kind, label, score, start_ms, end_ms, points, face, face_ms) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			c.ID, string(t.Kind), t.Label, t.Score, t.Start().Milliseconds(), t.End().Milliseconds(), string(pts), face, int64(t.FaceAt*1000)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) Tracks(ctx context.Context, clip int64) ([]Track, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, kind, label, start_ms, end_ms, face IS NOT NULL, face_ms, points FROM tracks WHERE clip_id = ? ORDER BY start_ms, id`, clip)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Track
	for rows.Next() {
		var t Track
		var from, to, at int64
		var kind, pts string
		if err := rows.Scan(&t.ID, &kind, &t.Label, &from, &to, &t.HasFace, &at, &pts); err != nil {
			return nil, err
		}
		t.Kind, t.Points = vision.Kind(kind), json.RawMessage(pts)
		t.Start, t.End, t.FaceAt = ms(from), ms(to), ms(at)
		out = append(out, t)
	}
	return out, rows.Err()
}

func ms(n int64) time.Duration { return time.Duration(n) * time.Millisecond }

// Face returns the JPEG of a track's face.
func (s *Store) Face(ctx context.Context, track int64) ([]byte, error) {
	var b []byte
	err := s.db.QueryRowContext(ctx, `SELECT face FROM tracks WHERE id = ? AND face IS NOT NULL`, track).Scan(&b)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("face: %w", err)
	}
	return b, nil
}
