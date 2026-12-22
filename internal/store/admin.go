package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

const adminSchema = `
CREATE TABLE IF NOT EXISTS settings (key TEXT PRIMARY KEY, value TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS sessions (hash TEXT PRIMARY KEY, until INTEGER NOT NULL);
`

func (s *Store) Setting(ctx context.Context, key string) (string, error) {
	var v string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM settings WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

func (s *Store) SetSetting(ctx context.Context, key, value string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO settings (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value)
	return err
}

func (s *Store) AddSession(ctx context.Context, hash string, until time.Time) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE until < ?`, time.Now().Unix()); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO sessions (hash, until) VALUES (?, ?) ON CONFLICT(hash) DO UPDATE SET until = excluded.until`, hash, until.Unix())
	return err
}

func (s *Store) Session(ctx context.Context, hash string) (time.Time, error) {
	var u int64
	err := s.db.QueryRowContext(ctx, `SELECT until FROM sessions WHERE hash = ?`, hash).Scan(&u)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, nil
	}
	return time.Unix(u, 0), err
}

func (s *Store) EndSession(ctx context.Context, hash string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE hash = ?`, hash)
	return err
}

func (s *Store) EndSessions(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions`)
	return err
}

// ---------- keeping clips ----------

// SetKept marks a clip to be kept: nothing in ClipVault deletes it until that is undone.
func (s *Store) SetKept(ctx context.Context, id int64, kept bool) error {
	r, err := s.db.ExecContext(ctx, `UPDATE clips SET kept = ? WHERE id = ?`, kept, id)
	if err != nil {
		return err
	}
	if n, err := r.RowsAffected(); err != nil || n == 0 {
		return errors.Join(err, ErrNotFound)
	}
	return nil
}

// DeleteUnlessKept calls remove and drops the clip, unless it is kept. The database stays locked
// for writing meanwhile, so a clip can't be marked at the very moment it is being deleted.
func (s *Store) DeleteUnlessKept(ctx context.Context, id int64, remove func() error) (deleted bool, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	r, err := tx.ExecContext(ctx, `UPDATE clips SET kept = 0 WHERE id = ? AND kept = 0`, id)
	if err != nil {
		return false, err
	}
	if n, err := r.RowsAffected(); err != nil || n == 0 {
		return false, err
	}
	if err := remove(); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM clips WHERE id = ?`, id); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

// OldestUnkept lists clips recorded before the cutoff that may be deleted, oldest first.
func (s *Store) OldestUnkept(ctx context.Context, before time.Time, limit int) ([]Clip, error) {
	return s.collect(ctx, `SELECT `+clipCols+` FROM clips WHERE kept = 0 AND recorded_at < ? ORDER BY recorded_at, id LIMIT ?`, before.UnixMilli(), limit)
}

// KeptOlderThan counts the kept clips a purge passes over.
func (s *Store) KeptOlderThan(ctx context.Context, cutoff time.Time) (n int, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM clips WHERE kept = 1 AND recorded_at < ?`, cutoff.UnixMilli()).Scan(&n)
	return n, err
}

// SomePaths returns a few clips, new and old, that ought to be on disk.
func (s *Store) SomePaths() ([]string, error) {
	var out []string
	for _, dir := range []string{"DESC", "ASC"} {
		c, err := s.collect(context.Background(), `SELECT `+clipCols+` FROM clips WHERE blob = 0 ORDER BY recorded_at `+dir+` LIMIT 20`)
		if err != nil {
			return nil, err
		}
		for _, c := range c {
			out = append(out, c.Path)
		}
	}
	return out, nil
}
