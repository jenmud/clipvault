package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// User may sign in. Admins can also delete and keep clips, and manage users.
type User struct {
	Name    string
	Hash    string // of the password
	Admin   bool
	Created time.Time
}

var (
	ErrUserExists = errors.New("there is already a user with that name")
	ErrLastAdmin  = errors.New("this is the only admin; add another one first")
)

// FirstUser is who the single password of earlier versions belongs to.
const FirstUser = "admin"

const userSchema = `
CREATE TABLE IF NOT EXISTS users (
	name    TEXT PRIMARY KEY,
	hash    TEXT    NOT NULL,
	admin   INTEGER NOT NULL DEFAULT 0,
	created INTEGER NOT NULL
);
CREATE TRIGGER IF NOT EXISTS user_gone AFTER DELETE ON users BEGIN
	DELETE FROM sessions WHERE user = old.name;
END;
`

func (s *Store) migrateUsers() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var n int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('sessions') WHERE name = 'user'`).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		if _, err := tx.Exec(`ALTER TABLE sessions ADD COLUMN user TEXT NOT NULL DEFAULT ''`); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(userSchema + userForgotten); err != nil {
		return err
	}
	// Before there were users there was one password.
	var old string
	switch err := tx.QueryRow(`SELECT value FROM settings WHERE key = 'password'`).Scan(&old); {
	case errors.Is(err, sql.ErrNoRows):
		return tx.Commit()
	case err != nil:
		return err
	}
	if _, err := tx.Exec(`INSERT INTO users (name, hash, admin, created) VALUES (?, ?, 1, ?) ON CONFLICT(name) DO NOTHING`, FirstUser, old, time.Now().Unix()); err != nil {
		return err
	}
	if _, err := tx.Exec(`UPDATE sessions SET user = ? WHERE user = ''`, FirstUser); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM settings WHERE key = 'password'`); err != nil {
		return err
	}
	return tx.Commit()
}

const userCols = `users.name, users.hash, users.admin, users.created`

func scanUser(r interface{ Scan(...any) error }, more ...any) (User, error) {
	var u User
	var at int64
	err := r.Scan(append([]any{&u.Name, &u.Hash, &u.Admin, &at}, more...)...)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	u.Created = time.Unix(at, 0)
	return u, err
}

// Users lists everyone, admins first.
func (s *Store) Users(ctx context.Context) ([]User, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+userCols+` FROM users ORDER BY admin DESC, name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// User returns ErrNotFound for a name nobody has.
func (s *Store) User(ctx context.Context, name string) (User, error) {
	return scanUser(s.db.QueryRowContext(ctx, `SELECT `+userCols+` FROM users WHERE name = ?`, name))
}

func (s *Store) AddUser(ctx context.Context, u User) error {
	r, err := s.db.ExecContext(ctx, `INSERT INTO users (name, hash, admin, created) VALUES (?, ?, ?, ?) ON CONFLICT(name) DO NOTHING`, u.Name, u.Hash, u.Admin, time.Now().Unix())
	if err != nil {
		return err
	}
	if n, err := r.RowsAffected(); err != nil || n == 0 {
		return errors.Join(err, ErrUserExists)
	}
	return nil
}

// SetHash changes a user's password and signs them out everywhere.
func (s *Store) SetHash(ctx context.Context, name, hash string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	r, err := tx.ExecContext(ctx, `UPDATE users SET hash = ? WHERE name = ?`, hash, name)
	if err != nil {
		return err
	}
	if n, err := r.RowsAffected(); err != nil || n == 0 {
		return errors.Join(err, ErrNotFound)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE user = ?`, name); err != nil {
		return err
	}
	return tx.Commit()
}

// RemoveUser also signs the user out. The last admin stays, or nobody could manage users.
func (s *Store) RemoveUser(ctx context.Context, name string) error {
	r, err := s.db.ExecContext(ctx, `DELETE FROM users WHERE name = ? AND (admin = 0 OR (SELECT COUNT(*) FROM users WHERE admin = 1) > 1)`, name)
	if err != nil {
		return err
	}
	if n, err := r.RowsAffected(); err != nil || n > 0 {
		return err
	}
	if _, err := s.User(ctx, name); err != nil {
		return err
	}
	return ErrLastAdmin
}

// ---------- sessions ----------

func (s *Store) AddSession(ctx context.Context, hash, user string, until time.Time) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE until < ?`, time.Now().Unix()); err != nil {
		return err
	}
	// Someone removed while signing in gets nothing.
	_, err := s.db.ExecContext(ctx, `INSERT INTO sessions (hash, user, until) SELECT ?, name, ? FROM users WHERE name = ?
		ON CONFLICT(hash) DO UPDATE SET until = excluded.until`, hash, until.Unix(), user)
	return err
}

// Session returns ErrNotFound when nobody is signed in with it.
func (s *Store) Session(ctx context.Context, hash string) (User, time.Time, error) {
	var until int64
	u, err := scanUser(s.db.QueryRowContext(ctx, `SELECT `+userCols+`, sessions.until FROM sessions JOIN users ON users.name = sessions.user WHERE sessions.hash = ?`, hash), &until)
	return u, time.Unix(until, 0), err
}

func (s *Store) EndSession(ctx context.Context, hash string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE hash = ?`, hash)
	return err
}
