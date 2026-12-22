package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"time"
)

// Clips can live inside the database instead of a folder. A video is cut into pieces, so that
// saving, playing and deleting one never holds the database for more than a moment.

// InDatabase stands for a thumbnail path when the picture is in the database.
const InDatabase = "db"

// KeyPrefix starts the path of a clip that is in the database: "db:front_door/20261222-101500_person.mp4".
const KeyPrefix = "db:"

const (
	pieceSize = 1 << 20
	perBlob   = 1 << 20 // pieces are numbered blob*perBlob + position
	perWrite  = 4
	// Empty space of this size stays in the file for the next clips; the rest goes back to the disk.
	reserve = 64 << 20
	// A clip half saved for this long never will be: the program that was saving it is gone.
	abandoned = time.Hour
)

const (
	blobWriting = 0
	blobReady   = 1
	blobGarbage = 2
)

const blobSchema = `
CREATE TABLE IF NOT EXISTS blobs (
	id      INTEGER PRIMARY KEY AUTOINCREMENT,
	state   INTEGER NOT NULL,
	size    INTEGER NOT NULL DEFAULT 0,
	sum     BLOB,
	started INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS blobs_state ON blobs(state) WHERE state != 1;
CREATE TABLE IF NOT EXISTS pieces (id INTEGER PRIMARY KEY, data BLOB NOT NULL);
CREATE TABLE IF NOT EXISTS thumbs (clip_id INTEGER PRIMARY KEY, data BLOB NOT NULL);
CREATE TRIGGER IF NOT EXISTS clip_data_gone AFTER DELETE ON clips BEGIN
	DELETE FROM thumbs WHERE clip_id = old.id;
	UPDATE blobs SET state = 2 WHERE id = old.blob;
END;
`

// UseForClips gets the database ready to hold clips. A file from before that needs converting
// once, or it could never give space back to the disk.
func (s *Store) UseForClips(ctx context.Context) error {
	c, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer c.Close()
	var mode int
	if err := c.QueryRowContext(ctx, `PRAGMA auto_vacuum`).Scan(&mode); err != nil || mode == 2 {
		return err
	}
	if _, err := c.ExecContext(ctx, `PRAGMA auto_vacuum = INCREMENTAL`); err != nil {
		return err
	}
	if _, err := c.ExecContext(ctx, `VACUUM`); err != nil {
		return fmt.Errorf("converting the database (is ClipVault still running?): %w", err)
	}
	return nil
}

// HasFiles reports whether any clip is still a separate file.
func (s *Store) HasFiles(ctx context.Context) (n int, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM clips WHERE blob = 0`).Scan(&n)
	return n, err
}

// ByPath finds a clip by its path or key.
func (s *Store) ByPath(ctx context.Context, path string) (Clip, error) {
	c, err := scanClip(s.db.QueryRowContext(ctx, `SELECT `+clipCols+` FROM clips WHERE path = ?`, path))
	if errors.Is(err, sql.ErrNoRows) {
		return c, ErrNotFound
	}
	return c, err
}

// Sum returns the SHA-256 of a clip in the database.
func (s *Store) Sum(ctx context.Context, blob int64) (sum []byte, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT sum FROM blobs WHERE id = ? AND state = 1`, blob).Scan(&sum)
	return sum, err
}

// SaveBlob copies a video into the database and reads it back to be sure. It belongs to no clip
// until AddStored; until then it is not to be seen, and is cleared away if that never happens.
func (s *Store) SaveBlob(ctx context.Context, r io.Reader) (blob, size int64, err error) {
	res, err := s.db.ExecContext(ctx, `INSERT INTO blobs (state, started) VALUES (?, ?)`, blobWriting, time.Now().Unix())
	if err != nil {
		return 0, 0, err
	}
	if blob, err = res.LastInsertId(); err != nil {
		return 0, 0, err
	}
	defer func() {
		if err != nil {
			s.DropBlob(blob)
		}
	}()
	h := sha256.New()
	r = io.TeeReader(r, h)
	buf := make([]byte, pieceSize*perWrite)
	for next := blob * perBlob; ; {
		n, rerr := io.ReadFull(r, buf)
		if rerr != nil && rerr != io.EOF && rerr != io.ErrUnexpectedEOF {
			return 0, 0, rerr
		}
		if size += int64(n); size > pieceSize*perBlob {
			return 0, 0, errors.New("the clip is too large")
		}
		if n > 0 {
			tx, err := s.db.BeginTx(ctx, nil)
			if err != nil {
				return 0, 0, err
			}
			for b := buf[:n]; len(b) > 0; next++ {
				p := b[:min(len(b), pieceSize)]
				b = b[len(p):]
				if _, err := tx.ExecContext(ctx, `INSERT INTO pieces (id, data) VALUES (?, ?)`, next, p); err != nil {
					tx.Rollback()
					return 0, 0, err
				}
			}
			if err := tx.Commit(); err != nil {
				return 0, 0, err
			}
		}
		if rerr != nil {
			break
		}
	}
	sum := h.Sum(nil)
	check := sha256.New()
	if _, err := io.Copy(check, s.OpenBlob(ctx, blob, size)); err != nil {
		return 0, 0, err
	}
	if !bytes.Equal(sum, sumOf(check)) {
		return 0, 0, errors.New("the clip read back from the database is not the one that was saved: is the disk failing?")
	}
	_, err = s.db.ExecContext(ctx, `UPDATE blobs SET size = ?, sum = ? WHERE id = ?`, size, sum, blob)
	return blob, size, err
}

func sumOf(h hash.Hash) []byte { return h.Sum(nil) }

// DropBlob gives up on a video that no clip uses.
func (s *Store) DropBlob(blob int64) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, _ = s.db.ExecContext(ctx, `UPDATE blobs SET state = ? WHERE id = ? AND state = ?`, blobGarbage, blob, blobWriting)
}

// AddStored makes a saved video a clip. If was is an existing clip, that one moves into the
// database and keeps its number, its keep mark and what was found in it.
func (s *Store) AddStored(ctx context.Context, c Clip, thumb []byte, was int64) (id int64, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	r, err := tx.ExecContext(ctx, `UPDATE blobs SET state = ? WHERE id = ? AND state = ?`, blobReady, c.Blob, blobWriting)
	if err != nil {
		return 0, err
	}
	if n, err := r.RowsAffected(); err != nil || n == 0 {
		return 0, errors.Join(err, errors.New("the saved video has gone"))
	}
	mark := ""
	if len(thumb) > 0 {
		mark = InDatabase
	}
	if was != 0 {
		r, err := tx.ExecContext(ctx, `UPDATE clips SET path = ?, blob = ?, size = ?, thumb = ? WHERE id = ? AND blob = 0`, c.Path, c.Blob, c.Size, mark, was)
		if err != nil {
			return 0, err
		}
		if n, err := r.RowsAffected(); err != nil || n == 0 {
			return 0, errors.Join(err, ErrNotFound)
		}
		id = was
	} else {
		r, err := tx.ExecContext(ctx, `INSERT INTO clips (id, path, blob, device, filename, size, recorded_at, duration_ms, mod_time, thumb, indexed_at)
			VALUES (`+nextID+`, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, c.Path, c.Blob, c.Device, c.Filename, c.Size, c.RecordedAt.UnixMilli(),
			c.Duration.Milliseconds(), c.ModTime.UnixMilli(), mark, time.Now().UnixMilli())
		if err != nil {
			return 0, err
		}
		if id, err = r.LastInsertId(); err != nil {
			return 0, err
		}
	}
	if len(thumb) > 0 {
		if _, err := tx.ExecContext(ctx, `INSERT INTO thumbs (clip_id, data) VALUES (?, ?) ON CONFLICT(clip_id) DO UPDATE SET data = excluded.data`, id, thumb); err != nil {
			return 0, err
		}
	}
	return id, tx.Commit()
}

// Thumb returns a thumbnail that is in the database.
func (s *Store) Thumb(ctx context.Context, clip int64) (b []byte, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT data FROM thumbs WHERE clip_id = ?`, clip).Scan(&b)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return b, err
}

// Open reads a clip, wherever it is.
func (s *Store) Open(ctx context.Context, c Clip) (io.ReadSeekCloser, error) {
	if c.Blob != 0 {
		return s.OpenBlob(ctx, c.Blob, c.Size), nil
	}
	return os.Open(c.Path)
}

// Blob reads a video from the database, one piece at a time.
type Blob struct {
	ctx      context.Context
	s        *Store
	id, size int64
	pos      int64
	have     int64 // the piece in buf
	buf      []byte
}

func (s *Store) OpenBlob(ctx context.Context, id, size int64) *Blob {
	return &Blob{ctx: ctx, s: s, id: id, size: size, have: -1}
}

func (b *Blob) Read(p []byte) (int, error) {
	if b.pos >= b.size {
		return 0, io.EOF
	}
	n := b.pos / pieceSize
	if n != b.have {
		b.have = -1
		if err := b.s.db.QueryRowContext(b.ctx, `SELECT data FROM pieces WHERE id = ?`, b.id*perBlob+n).Scan(&b.buf); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				err = ErrNotFound
			}
			return 0, err
		}
		b.have = n
	}
	at := int(b.pos % pieceSize)
	if at >= len(b.buf) {
		return 0, io.ErrUnexpectedEOF
	}
	c := copy(p, b.buf[at:])
	b.pos += int64(c)
	return c, nil
}

func (b *Blob) Seek(off int64, whence int) (int64, error) {
	switch whence {
	case io.SeekCurrent:
		off += b.pos
	case io.SeekEnd:
		off += b.size
	}
	if off < 0 {
		return 0, errors.New("seek before the start")
	}
	b.pos = off
	return off, nil
}

func (b *Blob) Close() error { return nil }

// Tidy erases videos whose clips were deleted and returns the space to the disk, in small steps.
func (s *Store) Tidy(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `UPDATE blobs SET state = ? WHERE state = ? AND started < ?`, blobGarbage, blobWriting, time.Now().Add(-abandoned).Unix()); err != nil {
		return err
	}
	for {
		var id int64
		err := s.db.QueryRowContext(ctx, `SELECT id FROM blobs WHERE state = ? LIMIT 1`, blobGarbage).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			break
		} else if err != nil {
			return err
		}
		for {
			r, err := s.db.ExecContext(ctx, `DELETE FROM pieces WHERE id IN (SELECT id FROM pieces WHERE id >= ? AND id < ? LIMIT 8)`, id*perBlob, (id+1)*perBlob)
			if err != nil {
				return err
			}
			if n, err := r.RowsAffected(); err != nil {
				return err
			} else if n == 0 {
				break
			}
			if err := pause(ctx); err != nil {
				return err
			}
		}
		if _, err := s.db.ExecContext(ctx, `DELETE FROM blobs WHERE id = ?`, id); err != nil {
			return err
		}
	}
	for last := int64(-1); ; {
		var free, page int64
		if err := s.db.QueryRowContext(ctx, `SELECT freelist_count, page_size FROM pragma_freelist_count, pragma_page_size`).Scan(&free, &page); err != nil {
			return err
		}
		extra := free - s.reserve/page
		if extra <= 0 || free == last {
			return nil
		}
		last = free
		if _, err := s.db.ExecContext(ctx, fmt.Sprintf(`PRAGMA incremental_vacuum(%d)`, min(extra, 2000))); err != nil {
			return err
		}
		if err := pause(ctx); err != nil {
			return err
		}
	}
}

// pause lets others write.
func pause(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(5 * time.Millisecond):
		return nil
	}
}

// Backup writes a complete copy of the database to a new file, also while ClipVault is running.
func (s *Store) Backup(ctx context.Context, to string) error {
	if _, err := os.Lstat(to); err == nil {
		return fmt.Errorf("%s already exists", to)
	}
	f, err := os.CreateTemp(filepath.Dir(to), "."+filepath.Base(to)+".*") // readable by this user only
	if err != nil {
		return err
	}
	tmp := f.Name()
	f.Close()
	defer os.Remove(tmp)
	defer os.Remove(tmp + "-journal")
	if _, err := s.db.ExecContext(ctx, `VACUUM INTO ?`, tmp); err != nil {
		return err
	}
	if f, err = os.OpenFile(tmp, os.O_RDWR, 0); err != nil {
		return err
	}
	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		return err
	}
	return os.Rename(tmp, to)
}

// Stored lists the clips that are in the database, oldest first.
func (s *Store) Stored(ctx context.Context) ([]Clip, error) {
	return s.collect(ctx, `SELECT `+clipCols+` FROM clips WHERE blob != 0 ORDER BY recorded_at, id`)
}

// HasStored reports whether any clip is in the database.
func (s *Store) HasStored(ctx context.Context) (yes bool, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM clips WHERE blob != 0)`).Scan(&yes)
	return yes, err
}
