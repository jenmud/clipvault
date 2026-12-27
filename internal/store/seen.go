package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"clipvault/internal/vision"
)

// Seen is a summary of what was found in a clip.
type Seen struct {
	State                            int // one of the below
	People, Faces, Vehicles, Animals int
	Still                            bool // searched, and nothing moves in it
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

// still is the condition for clips in which nothing moves. Those that someone recorded by hand or
// keeps don't count, nor do those a doorbell or a sound set off: there the picture isn't the point.
// Nor do those Google saw a person in: the clip starts seconds later, when they may have left.
// Clips fetched from Google always show.
// A clip that waits for a better search doesn't either, until that is done.
const still = `(seen = 1 AND kept = 0 AND filename NOT GLOB '*_manual.*' AND filename NOT GLOB '*_sound.*' AND filename NOT GLOB '*_doorbell.*' AND filename NOT GLOB '*_person.*' AND filename NOT GLOB '*_google.*'
	AND NOT EXISTS (SELECT 1 FROM tracks WHERE tracks.clip_id = clips.id))`

// Filter narrows the library. The zero value shows everything but clips in which nothing moves.
type Filter string

const (
	Everything Filter = ""
	People     Filter = "people"
	Faces      Filter = "faces"
	Vehicles   Filter = "vehicles"
	Animals    Filter = "animals"
	Kept       Filter = "kept"
	Google     Filter = "google" // fetched from Google
	Still      Filter = "still"
	All        Filter = "all" // really every clip; not for pages
)

var Filters = []Filter{Everything, People, Faces, Vehicles, Animals, Kept, Google, Still}

// ParseFilter returns Everything for anything it doesn't know. After a colon may come the numbers
// of tracks picked by their picture, as in "people:12,15": then only their clips are shown.
func ParseFilter(s string) Filter {
	s, picks, _ := strings.Cut(s, ":")
	for _, f := range Filters {
		if string(f) == s {
			return f.Pick(numbers(picks)...)
		}
	}
	return Everything
}

func numbers(list string) (out []int64) {
	for _, s := range strings.Split(list, ",") {
		if n, err := strconv.ParseInt(s, 10, 64); err == nil && n > 0 && len(out) < 100 && !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	return out
}

// Base is the filter without the picked tracks.
func (f Filter) Base() Filter {
	s, _, _ := strings.Cut(string(f), ":")
	return Filter(s)
}

// Picks are the numbers of the picked tracks.
func (f Filter) Picks() []int64 {
	_, s, _ := strings.Cut(string(f), ":")
	return numbers(s)
}

// Pick returns the filter with these tracks picked instead.
func (f Filter) Pick(ids ...int64) Filter {
	f = f.Base()
	if len(ids) == 0 || f.sighting() == "" {
		return f
	}
	return Filter(fmt.Sprintf("%s:%s", f, commas(ids)))
}

func commas(ids []int64) string {
	s := make([]string, len(ids))
	for i, n := range ids {
		s[i] = strconv.FormatInt(n, 10)
	}
	return strings.Join(s, ",")
}

// where is safe to put in a query: it only ever yields one of a few fixed column names and numbers.
func (f Filter) where() string {
	if f == All {
		return "1"
	}
	f = ParseFilter(string(f))
	switch f {
	case Everything:
		return "NOT " + still
	case Still:
		return still
	case Google:
		return "filename GLOB '*_google.*'"
	}
	w := string(f.Base()) + " > 0"
	if p := f.Picks(); len(p) > 0 {
		w += " AND id IN (SELECT clip_id FROM tracks WHERE tracks.id IN (" + commas(p) + "))"
	}
	return w
}

// sighting is the condition for the tracks to show pictures of, or "" for a filter without any.
func (f Filter) sighting() string {
	switch f.Base() {
	case People:
		return "kind = 'person' AND picture IS NOT NULL"
	case Faces:
		return "face IS NOT NULL"
	case Vehicles:
		return "kind = 'vehicle' AND picture IS NOT NULL"
	case Animals:
		return "kind = 'animal' AND picture IS NOT NULL"
	}
	return ""
}

// Finds reports whether the filter is for something that is found by searching the clips.
func (f Filter) Finds() bool { return f.sighting() != "" }

// Sighting is one person or thing in one clip, to pick clips by.
type Sighting struct {
	ID     int64 // of the track
	Device string
	Label  string
	At     time.Time
}

// Sightings lists what a filter found, newest first. Picking some does not hide the others.
func (s *Store) Sightings(ctx context.Context, f Filter, limit int) ([]Sighting, error) {
	cond := f.sighting()
	if cond == "" {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT tracks.id, clips.device, tracks.label, clips.recorded_at + tracks.start_ms
		FROM tracks JOIN clips ON clips.id = tracks.clip_id WHERE `+cond+`
		ORDER BY clips.recorded_at DESC, tracks.start_ms, tracks.id LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Sighting
	for rows.Next() {
		var g Sighting
		var at int64
		if err := rows.Scan(&g.ID, &g.Device, &g.Label, &at); err != nil {
			return nil, err
		}
		g.At = time.UnixMilli(at)
		out = append(out, g)
	}
	return out, rows.Err()
}

// Matches is for clips that come in while a page is open. Picked tracks are never in a new one.
func (f Filter) Matches(c Clip) bool {
	if len(f.Picks()) > 0 {
		return false
	}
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
	case Google:
		return c.Trigger() == "google"
	case Still:
		return c.Seen.Still
	case Everything:
		return !c.Seen.Still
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
	face_ms  INTEGER NOT NULL DEFAULT 0,
	picture  BLOB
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
	if _, err := s.db.Exec(seenSchema + adminSchema + blobSchema + lastIDSchema + watchedSchema); err != nil {
		return err
	}
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('tracks') WHERE name = 'picture'`).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		if _, err := s.db.Exec(`ALTER TABLE tracks ADD COLUMN picture BLOB`); err != nil {
			return err
		}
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
		var face, picture any // NULL when there is none
		if len(t.Face) > 0 {
			face = t.Face
		}
		if len(t.Picture) > 0 {
			picture = t.Picture
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO tracks (clip_id, kind, label, score, start_ms, end_ms, points, face, face_ms, picture) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			c.ID, string(t.Kind), t.Label, t.Score, t.Start().Milliseconds(), t.End().Milliseconds(), string(pts), face, int64(t.FaceAt*1000), picture); err != nil {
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
	return s.jpeg(ctx, "face", track)
}

// Picture returns the JPEG of the whole person or thing.
func (s *Store) Picture(ctx context.Context, track int64) ([]byte, error) {
	return s.jpeg(ctx, "picture", track)
}

func (s *Store) jpeg(ctx context.Context, col string, track int64) ([]byte, error) {
	var b []byte
	err := s.db.QueryRowContext(ctx, `SELECT `+col+` FROM tracks WHERE id = ? AND `+col+` IS NOT NULL`, track).Scan(&b)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("%s: %w", col, err)
	}
	return b, nil
}
