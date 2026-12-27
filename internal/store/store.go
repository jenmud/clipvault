// Package store keeps the clip index in SQLite.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	_ "github.com/ncruces/go-sqlite3/driver" // pure-Go SQLite (no cgo)
	_ "github.com/ncruces/go-sqlite3/embed"
)

var ErrNotFound = errors.New("clip not found")

type Clip struct {
	ID         int64
	Path       string // absolute path on disk, or its key when it is in the database
	Blob       int64  // its video in the database, 0 when it is a file
	Device     string // raw device key, e.g. "front_door"
	Filename   string
	Size       int64
	RecordedAt time.Time
	Duration   time.Duration // 0 = unknown
	ModTime    time.Time
	Thumb      string // absolute path to thumbnail, InDatabase, or "" if none
	Seen       Seen   // what was found in it
	Kept       bool   // never deleted by ClipVault
}

// DeviceName is the pretty label: "front_door" -> "Front Door".
func (c Clip) DeviceName() string { return DeviceName(c.Device) }

// Trigger is what set the clip off, read from names like 20261222-101500_person.mp4.
// It is "" for clips recorded by something else.
func (c Clip) Trigger() string {
	stem := strings.TrimSuffix(c.Filename, filepath.Ext(c.Filename))
	switch t := stem[strings.LastIndexByte(stem, '_')+1:]; t {
	case "person", "motion", "doorbell", "sound", "manual", "google":
		return t
	}
	return ""
}

func (c Clip) DeviceSlug() string { return Slug(c.Device) }

type Device struct {
	Key    string
	Count  int
	Bytes  int64
	Latest time.Time
	New    int // clips the user has not watched yet; the pages fill this in
}

func (d Device) Name() string { return DeviceName(d.Key) }
func (d Device) Slug() string { return Slug(d.Key) }

type Store struct {
	db      *sql.DB
	reserve int64
}

const schema = `
CREATE TABLE IF NOT EXISTS clips (
	id          INTEGER PRIMARY KEY,
	path        TEXT    NOT NULL UNIQUE,
	device      TEXT    NOT NULL,
	filename    TEXT    NOT NULL,
	size        INTEGER NOT NULL,
	recorded_at INTEGER NOT NULL,          -- unix ms
	duration_ms INTEGER NOT NULL DEFAULT 0,
	mod_time    INTEGER NOT NULL,          -- unix ms
	thumb       TEXT    NOT NULL DEFAULT '',
	indexed_at  INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS clips_device_time ON clips(device, recorded_at DESC, id DESC);
CREATE INDEX IF NOT EXISTS clips_time ON clips(recorded_at);
`

func Open(path string) (*Store, error) {
	// It holds the password's hash and faces: for this user only.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	f.Close()
	dsn := "file:" + path + "?_pragma=journal_mode(wal)&_pragma=busy_timeout(5000)&_pragma=synchronous(full)&_pragma=journal_size_limit(67108864)&_pragma=secure_delete(on)&_txlock=immediate"
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	s := &Store{db: db, reserve: reserve}
	if err := s.migrateSeen(); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	for _, suffix := range []string{"", "-wal", "-shm"} { // SQLite makes its side files readable by all
		if err := os.Chmod(path+suffix, 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
			db.Close()
			return nil, fmt.Errorf("protect database: %w", err)
		}
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

const clipCols = `id, path, device, filename, size, recorded_at, duration_ms, mod_time, thumb, seen, people, faces, vehicles, animals, kept, blob, ` + still

func scanClip(r interface{ Scan(...any) error }) (Clip, error) {
	var c Clip
	var rec, dur, mod int64
	err := r.Scan(&c.ID, &c.Path, &c.Device, &c.Filename, &c.Size, &rec, &dur, &mod, &c.Thumb,
		&c.Seen.State, &c.Seen.People, &c.Seen.Faces, &c.Seen.Vehicles, &c.Seen.Animals, &c.Kept, &c.Blob, &c.Seen.Still)
	c.RecordedAt = time.UnixMilli(rec)
	c.Duration = time.Duration(dur) * time.Millisecond
	c.ModTime = time.UnixMilli(mod)
	return c, err
}

func (s *Store) collect(ctx context.Context, q string, args ...any) ([]Clip, error) {
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Clip
	for rows.Next() {
		c, err := scanClip(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// nextID numbers a new clip. SQLite would hand a deleted clip's number to the next one, and a
// page left open would then play, or delete, the wrong clip.
const nextID = `(SELECT MAX(
	COALESCE((SELECT MAX(id) FROM clips), 0),
	COALESCE((SELECT CAST(value AS INTEGER) FROM settings WHERE key = 'last_clip'), 0)) + 1)`

const lastIDSchema = `
CREATE TRIGGER IF NOT EXISTS clip_number_used AFTER DELETE ON clips BEGIN
	INSERT INTO settings (key, value) VALUES ('last_clip', old.id)
	ON CONFLICT(key) DO UPDATE SET value = MAX(CAST(value AS INTEGER), old.id);
END;
`

// Upsert inserts or updates a clip by path and returns its id.
func (s *Store) Upsert(ctx context.Context, c Clip) (int64, error) {
	var id int64
	err := s.db.QueryRowContext(ctx, `
		INSERT INTO clips (id, path, device, filename, size, recorded_at, duration_ms, mod_time, thumb, indexed_at)
		VALUES (`+nextID+`, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(path) DO UPDATE SET
			device=excluded.device, filename=excluded.filename, size=excluded.size,
			recorded_at=excluded.recorded_at, duration_ms=excluded.duration_ms,
			mod_time=excluded.mod_time, thumb=excluded.thumb, indexed_at=excluded.indexed_at,
			seen=0, people=0, faces=0, vehicles=0, animals=0
		RETURNING id`,
		c.Path, c.Device, c.Filename, c.Size, c.RecordedAt.UnixMilli(), c.Duration.Milliseconds(),
		c.ModTime.UnixMilli(), c.Thumb, time.Now().UnixMilli(),
	).Scan(&id)
	return id, err
}

// Fingerprint returns size and mtime for a known path, so unchanged files can be skipped.
func (s *Store) Fingerprint(ctx context.Context, path string) (size int64, mod time.Time, ok bool, err error) {
	var m int64
	err = s.db.QueryRowContext(ctx, `SELECT size, mod_time FROM clips WHERE path = ?`, path).Scan(&size, &m)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, time.Time{}, false, nil
	}
	return size, time.UnixMilli(m), err == nil, err
}

func (s *Store) Get(ctx context.Context, id int64) (Clip, error) {
	c, err := scanClip(s.db.QueryRowContext(ctx, `SELECT `+clipCols+` FROM clips WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return c, ErrNotFound
	}
	return c, err
}

// DeleteByPath removes a clip (and anything under it, if path is a folder). Returns removed clips.
func (s *Store) DeleteByPath(ctx context.Context, path string) ([]Clip, error) {
	prefix := strings.TrimSuffix(path, "/") + "/"
	gone, err := s.collect(ctx, `SELECT `+clipCols+` FROM clips WHERE path = ? OR substr(path, 1, ?) = ?`, path, len(prefix), prefix)
	if err != nil || len(gone) == 0 {
		return nil, err
	}
	for _, c := range gone {
		if _, err := s.db.ExecContext(ctx, `DELETE FROM clips WHERE id = ?`, c.ID); err != nil {
			return nil, err
		}
	}
	return gone, nil
}

func (s *Store) DeleteID(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM clips WHERE id = ?`, id)
	return err
}

// Paths lists every clip that is a file (used to reconcile deletions).
func (s *Store) Paths(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT path FROM clips WHERE blob = 0`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// Devices returns one summary per device, the most recently active first.
func (s *Store) Devices(ctx context.Context, f Filter) ([]Device, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT device, COUNT(*), SUM(size), MAX(recorded_at)
		FROM clips WHERE `+f.where()+` GROUP BY device ORDER BY MAX(recorded_at) DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Device
	for rows.Next() {
		var d Device
		var latest int64
		if err := rows.Scan(&d.Key, &d.Count, &d.Bytes, &latest); err != nil {
			return nil, err
		}
		d.Latest = time.UnixMilli(latest)
		out = append(out, d)
	}
	return out, rows.Err()
}

// DeviceBySlug maps a URL slug back to the raw device key.
func (s *Store) DeviceBySlug(ctx context.Context, slug string) (Device, error) {
	devs, err := s.Devices(ctx, All)
	if err != nil {
		return Device{}, err
	}
	for _, d := range devs {
		if d.Slug() == slug {
			return d, nil
		}
	}
	return Device{}, ErrNotFound
}

// Cursor marks a position in a newest-first list.
type Cursor struct {
	At time.Time
	ID int64
}

// ClipsByDevice returns clips newest first. A zero cursor starts at the newest clip.
func (s *Store) ClipsByDevice(ctx context.Context, f Filter, device string, after Cursor, limit int) ([]Clip, error) {
	if after.ID == 0 {
		return s.collect(ctx, `SELECT `+clipCols+` FROM clips WHERE `+f.where()+` AND device = ?
			ORDER BY recorded_at DESC, id DESC LIMIT ?`, device, limit)
	}
	ms := after.At.UnixMilli()
	return s.collect(ctx, `SELECT `+clipCols+` FROM clips WHERE `+f.where()+` AND device = ?
		AND (recorded_at < ? OR (recorded_at = ? AND id < ?))
		ORDER BY recorded_at DESC, id DESC LIMIT ?`, device, ms, ms, after.ID, limit)
}

// Newer returns the clips from the same device that came right after c, the closest first.
func (s *Store) Newer(ctx context.Context, f Filter, c Clip, limit int) ([]Clip, error) {
	ms := c.RecordedAt.UnixMilli()
	return s.collect(ctx, `SELECT `+clipCols+` FROM clips WHERE `+f.where()+` AND device = ?
		AND (recorded_at > ? OR (recorded_at = ? AND id > ?))
		ORDER BY recorded_at ASC, id ASC LIMIT ?`, c.Device, ms, ms, c.ID, limit)
}

// Neighbors returns the newer and older clip from the same device (either may be nil).
func (s *Store) Neighbors(ctx context.Context, f Filter, c Clip) (newer, older *Clip, err error) {
	n, err := s.Newer(ctx, f, c, 1)
	if err != nil {
		return nil, nil, err
	}
	o, err := s.ClipsByDevice(ctx, f, c.Device, Cursor{At: c.RecordedAt, ID: c.ID}, 1)
	if err != nil {
		return nil, nil, err
	}
	if len(n) == 1 {
		newer = &n[0]
	}
	if len(o) == 1 {
		older = &o[0]
	}
	return newer, older, nil
}

// OlderThan returns every clip recorded before the cutoff, except those marked to be kept.
func (s *Store) OlderThan(ctx context.Context, cutoff time.Time) ([]Clip, error) {
	return s.collect(ctx, `SELECT `+clipCols+` FROM clips WHERE kept = 0 AND recorded_at < ? ORDER BY recorded_at`, cutoff.UnixMilli())
}

type Totals struct {
	Clips   int
	Bytes   int64
	Devices int
	Today   int
	Still   int // clips in which nothing moves
}

func (s *Store) Totals(ctx context.Context) (Totals, error) {
	var t Totals
	y, m, d := time.Now().Date()
	midnight := time.Date(y, m, d, 0, 0, 0, 0, time.Local).UnixMilli()
	err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*), COALESCE(SUM(size),0), COUNT(DISTINCT device),
		       COALESCE(SUM(CASE WHEN recorded_at >= ? THEN 1 ELSE 0 END),0),
		       COALESCE(SUM(`+still+`),0)
		FROM clips`, midnight).Scan(&t.Clips, &t.Bytes, &t.Devices, &t.Today, &t.Still)
	return t, err
}

// DeviceName turns a raw key into a label: "camera.front_door" -> "Front Door".
func DeviceName(key string) string {
	k := strings.TrimPrefix(key, "camera.")
	k = strings.NewReplacer("_", " ", "-", " ", ".", " ").Replace(k)
	words := strings.Fields(k)
	for i, w := range words {
		r := []rune(w)
		r[0] = unicode.ToUpper(r[0])
		words[i] = string(r)
	}
	if len(words) == 0 {
		return "Unsorted"
	}
	return strings.Join(words, " ")
}

// Slug makes a URL/ID-safe key: "Front Door" -> "front-door".
func Slug(key string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(key) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
			dash = false
		} else if !dash && b.Len() > 0 {
			b.WriteByte('-')
			dash = true
		}
	}
	s := strings.TrimSuffix(b.String(), "-")
	if s == "" {
		return "unsorted"
	}
	return s
}
