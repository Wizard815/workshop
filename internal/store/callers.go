package store

import "database/sql"

// CallerRow is an app key made on the dashboard (the Callers card). Only
// the key's hash is kept; the key itself is shown once when it is made.
type CallerRow struct {
	Name     string `json:"name"`
	Hash     string `json:"-"` // hex sha256 of the key
	Limits   string `json:"limits"`
	Defaults string `json:"defaults,omitempty"`
	Note     string `json:"note,omitempty"`
	Off      bool   `json:"off"`
	Created  int64  `json:"created"`
	Rotated  int64  `json:"rotated,omitempty"`
	LastUsed int64  `json:"last_used,omitempty"`
}

const callerSchema = `
CREATE TABLE IF NOT EXISTS callers (
	name TEXT PRIMARY KEY, hash TEXT NOT NULL, limits TEXT NOT NULL, defaults TEXT, note TEXT,
	off INTEGER, created INTEGER, rotated INTEGER, last_used INTEGER
);
`

// PutCaller adds or replaces a dashboard caller.
func (s *Store) PutCaller(x CallerRow) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`INSERT INTO callers (name, hash, limits, defaults, note, off, created, rotated, last_used) VALUES (?,?,?,?,?,?,?,?,?)
		ON CONFLICT(name) DO UPDATE SET hash=excluded.hash, limits=excluded.limits, defaults=excluded.defaults, note=excluded.note,
		off=excluded.off, created=excluded.created, rotated=excluded.rotated, last_used=excluded.last_used`,
		x.Name, x.Hash, x.Limits, x.Defaults, x.Note, x.Off, x.Created, x.Rotated, x.LastUsed)
	return err
}

// DeleteCaller removes a dashboard caller; its past runs stay in the history.
func (s *Store) DeleteCaller(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`DELETE FROM callers WHERE name = ?`, name)
	return err
}

// Callers lists the dashboard callers by name.
func (s *Store) Callers() ([]CallerRow, error) {
	rows, err := s.db.Query(`SELECT name, hash, limits, defaults, note, off, created, rotated, last_used FROM callers ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []CallerRow{}
	for rows.Next() {
		var x CallerRow
		var defaults, note sql.NullString
		var rotated, used sql.NullInt64
		if err := rows.Scan(&x.Name, &x.Hash, &x.Limits, &defaults, &note, &x.Off, &x.Created, &rotated, &used); err != nil {
			return nil, err
		}
		x.Defaults, x.Note, x.Rotated, x.LastUsed = defaults.String, note.String, rotated.Int64, used.Int64
		out = append(out, x)
	}
	return out, rows.Err()
}
