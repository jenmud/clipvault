package store

import (
	"context"

	"clipvault/internal/vision"
)

// What someone has watched. A clip is new to everyone who has no line here for it. Without sign-in
// there is only one someone, whose name is "".
const watchedSchema = `
CREATE TABLE IF NOT EXISTS watched (
	clip_id INTEGER NOT NULL,
	user    TEXT    NOT NULL,
	PRIMARY KEY (clip_id, user)
) WITHOUT ROWID;
CREATE TRIGGER IF NOT EXISTS clip_forgotten AFTER DELETE ON clips BEGIN
	DELETE FROM watched WHERE clip_id = old.id;
END;
`

// userForgotten needs the table of users. Someone new may get the name of someone who left.
const userForgotten = `
CREATE TRIGGER IF NOT EXISTS user_forgotten AFTER DELETE ON users BEGIN
	DELETE FROM watched WHERE user = old.name;
END;
`

const isNew = `NOT EXISTS (SELECT 1 FROM watched WHERE watched.clip_id = clips.id AND watched.user = ?)`

// SetWatched reports whether the clip was new to this user until now.
func (s *Store) SetWatched(ctx context.Context, user string, clip int64) (bool, error) {
	r, err := s.db.ExecContext(ctx, `INSERT INTO watched (clip_id, user) SELECT id, ? FROM clips WHERE id = ? ON CONFLICT DO NOTHING`, user, clip)
	if err != nil {
		return false, err
	}
	n, err := r.RowsAffected()
	return n > 0, err
}

// SetAllWatched marks every clip there is as watched by this user.
func (s *Store) SetAllWatched(ctx context.Context, user string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO watched (clip_id, user) SELECT id, ? FROM clips WHERE true ON CONFLICT DO NOTHING`, user)
	return err
}

// Spot is a sort of thing found in a clip, such as a dog.
type Spot struct {
	Kind  vision.Kind
	Label string
}

// spotOrder puts what matters most first.
const spotOrder = `CASE kind WHEN 'person' THEN 0 WHEN 'animal' THEN 1 WHEN 'vehicle' THEN 2 ELSE 3 END, label`

// About is what a clip's card says besides the clip itself.
type About struct {
	New   bool // not watched by this user
	Spots []Spot
}

func (s *Store) About(ctx context.Context, user string, clips []Clip) (map[int64]About, error) {
	out := make(map[int64]About, len(clips))
	if len(clips) == 0 {
		return out, nil
	}
	ids := make([]int64, len(clips))
	for i, c := range clips {
		ids[i] = c.ID
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, `+isNew+` FROM clips WHERE id IN (`+commas(ids)+`)`, user)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var a About
		if err := rows.Scan(&id, &a.New); err != nil {
			return nil, err
		}
		out[id] = a
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	spots, err := s.db.QueryContext(ctx, `SELECT DISTINCT clip_id, kind, label FROM tracks WHERE clip_id IN (`+commas(ids)+`) ORDER BY `+spotOrder)
	if err != nil {
		return nil, err
	}
	defer spots.Close()
	for spots.Next() {
		var id int64
		var kind, label string
		if err := spots.Scan(&id, &kind, &label); err != nil {
			return nil, err
		}
		a := out[id]
		a.Spots = append(a.Spots, Spot{vision.Kind(kind), label})
		out[id] = a
	}
	return out, spots.Err()
}

// News is what a user has not watched yet from one camera.
type News struct {
	Device  string
	Count   int
	Waiting int // of those, how many have yet to be searched
	Spots   []Spot
}

// News lists the cameras with new clips, the most recently active first.
func (s *Store) News(ctx context.Context, user string, f Filter) ([]News, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT device, COUNT(*), SUM(seen = 0) FROM clips WHERE `+f.where()+` AND `+isNew+`
		GROUP BY device ORDER BY MAX(recorded_at) DESC`, user)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []News
	at := map[string]int{}
	for rows.Next() {
		var n News
		if err := rows.Scan(&n.Device, &n.Count, &n.Waiting); err != nil {
			return nil, err
		}
		at[n.Device] = len(out)
		out = append(out, n)
	}
	if err := rows.Err(); err != nil || len(out) == 0 {
		return out, err
	}
	spots, err := s.db.QueryContext(ctx, `SELECT DISTINCT new.device, kind, label FROM tracks
		JOIN (SELECT id, device FROM clips WHERE `+f.where()+` AND `+isNew+`) AS new ON new.id = clip_id ORDER BY `+spotOrder, user)
	if err != nil {
		return nil, err
	}
	defer spots.Close()
	for spots.Next() {
		var device, kind, label string
		if err := spots.Scan(&device, &kind, &label); err != nil {
			return nil, err
		}
		if i, ok := at[device]; ok { // a clip may have come in between the two questions
			out[i].Spots = append(out[i].Spots, Spot{vision.Kind(kind), label})
		}
	}
	return out, spots.Err()
}
