package store

import "database/sql"

// Schedule is a job that repeats: every day at a time (At, on Days), or
// every Every seconds. Spec is the request as JSON, kept whole so each run
// gets the same files and env; it never leaves Workshop.
type Schedule struct {
	ID        string `json:"id"`
	Caller    string `json:"caller"`
	Title     string `json:"title"`
	Spec      string `json:"-"`
	At        string `json:"at,omitempty"`   // "03:00", Workshop's time zone
	Days      string `json:"days,omitempty"` // "mon,wed,fri"; empty = every day
	Every     int64  `json:"every,omitempty"`
	Paused    bool   `json:"paused"`
	NextAt    int64  `json:"next_at"`
	LastAt    int64  `json:"last_at,omitempty"`
	LastRun   string `json:"last_run,omitempty"`
	LastError string `json:"last_error,omitempty"`
	Runs      int    `json:"runs"`
	Created   int64  `json:"created"`
}

const scheduleSchema = `
CREATE TABLE IF NOT EXISTS schedules (
	id TEXT PRIMARY KEY, caller TEXT NOT NULL, title TEXT, spec TEXT NOT NULL, at TEXT, days TEXT, every INTEGER,
	paused INTEGER, next_at INTEGER, last_at INTEGER, last_run TEXT, last_error TEXT, runs INTEGER, created INTEGER
);
CREATE INDEX IF NOT EXISTS schedules_next ON schedules(next_at);
`

// PutSchedule adds or replaces a schedule.
func (s *Store) PutSchedule(x Schedule) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`INSERT INTO schedules (id, caller, title, spec, at, days, every, paused, next_at, last_at, last_run, last_error, runs, created)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET caller=excluded.caller, title=excluded.title, spec=excluded.spec, at=excluded.at, days=excluded.days,
		every=excluded.every, paused=excluded.paused, next_at=excluded.next_at, last_at=excluded.last_at, last_run=excluded.last_run,
		last_error=excluded.last_error, runs=excluded.runs, created=excluded.created`,
		x.ID, x.Caller, x.Title, x.Spec, x.At, x.Days, x.Every, x.Paused, x.NextAt, x.LastAt, x.LastRun, x.LastError, x.Runs, x.Created)
	return err
}

// DeleteSchedule removes a schedule; its past runs stay in the history.
func (s *Store) DeleteSchedule(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`DELETE FROM schedules WHERE id = ?`, id)
	return err
}

// Schedules lists schedules, one caller's or ("") everyone's, oldest first.
func (s *Store) Schedules(caller string) ([]Schedule, error) {
	q, args := `SELECT id, caller, title, spec, at, days, every, paused, next_at, last_at, last_run, last_error, runs, created FROM schedules`, []any{}
	if caller != "" {
		q += ` WHERE caller = ?`
		args = append(args, caller)
	}
	rows, err := s.db.Query(q+` ORDER BY created, id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Schedule{}
	for rows.Next() {
		var x Schedule
		var at, days, lastRun, lastErr, title sql.NullString
		if err := rows.Scan(&x.ID, &x.Caller, &title, &x.Spec, &at, &days, &x.Every, &x.Paused, &x.NextAt, &x.LastAt, &lastRun, &lastErr, &x.Runs, &x.Created); err != nil {
			return nil, err
		}
		x.Title, x.At, x.Days, x.LastRun, x.LastError = title.String, at.String, days.String, lastRun.String, lastErr.String
		out = append(out, x)
	}
	return out, rows.Err()
}

// Schedule gives one schedule.
func (s *Store) Schedule(id string) (Schedule, bool) {
	all, err := s.Schedules("")
	if err != nil {
		return Schedule{}, false
	}
	for _, x := range all {
		if x.ID == id {
			return x, true
		}
	}
	return Schedule{}, false
}
