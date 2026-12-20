// Package store keeps Workshop's run history in SQLite: one row per run, and
// the end of each run's log, so old runs stay searchable after their folders
// are cleaned up. The run folders (run.json, output.log, out.tar.gz) stay the
// truth while a run is kept; the database can be rebuilt from them.
package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	_ "modernc.org/sqlite"
)

// Row is one run as the history keeps it. JSON is the run as callers see it
// (no job keys, env values or file contents).
type Row struct {
	ID           string  `json:"id"`
	Caller       string  `json:"caller"`
	Kind         string  `json:"kind"`
	Backend      string  `json:"backend"`
	State        string  `json:"state"`
	Title        string  `json:"title"`
	Test         string  `json:"test,omitempty"`
	Image        string  `json:"image"`
	GPU          string  `json:"gpu,omitempty"`
	CPUs         float64 `json:"cpus"`
	MemoryMB     int64   `json:"memory_mb"`
	Command      string  `json:"command,omitempty"`
	Runner       string  `json:"runner,omitempty"`
	Created      int64   `json:"created"`
	Started      int64   `json:"started,omitempty"`
	Finished     int64   `json:"finished,omitempty"`
	ExitCode     *int    `json:"exit_code,omitempty"`
	Error        string  `json:"error,omitempty"`
	Note         string  `json:"note,omitempty"`
	RetryOf      string  `json:"retry_of,omitempty"`
	RetriedAs    string  `json:"retried_as,omitempty"`
	PeakMemoryMB float64 `json:"peak_memory_mb,omitempty"`
	PeakCores    float64 `json:"peak_cores,omitempty"`
	LogBytes     int64   `json:"log_bytes"`
	OutBytes     int64   `json:"out_bytes,omitempty"`
	GPUReason    string  `json:"gpu_reason,omitempty"` // from JSON when read back
	Node         string  `json:"node,omitempty"`       // from JSON when read back
	JSON         string  `json:"-"`
}

// Store is the history database.
type Store struct {
	db *sql.DB
	mu sync.Mutex
}

const schema = `
CREATE TABLE IF NOT EXISTS runs (
	id TEXT PRIMARY KEY, caller TEXT NOT NULL, kind TEXT, backend TEXT, state TEXT,
	title TEXT, test TEXT, image TEXT, gpu TEXT, cpus REAL, memory_mb INTEGER, command TEXT, runner TEXT,
	created INTEGER, started INTEGER, finished INTEGER, exit_code INTEGER, error TEXT, note TEXT,
	retry_of TEXT, retried_as TEXT, peak_memory_mb REAL, peak_cores REAL, log_bytes INTEGER, out_bytes INTEGER,
	json TEXT
);
CREATE INDEX IF NOT EXISTS runs_caller ON runs(caller, created);
CREATE INDEX IF NOT EXISTS runs_created ON runs(created);
CREATE TABLE IF NOT EXISTS logs (id TEXT PRIMARY KEY, tail TEXT NOT NULL);
`

// Open opens (or makes) the database at path.
func Open(path string) (*Store, error) {
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema + scheduleSchema + callerSchema); err != nil {
		db.Close()
		return nil, fmt.Errorf("history database %s: %w", path, err)
	}
	return &Store{db: db}, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// Put adds or updates a run.
func (s *Store) Put(r Row) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var exit any
	if r.ExitCode != nil {
		exit = *r.ExitCode
	}
	_, err := s.db.Exec(`INSERT INTO runs (id, caller, kind, backend, state, title, test, image, gpu, cpus, memory_mb, command, runner,
		created, started, finished, exit_code, error, note, retry_of, retried_as, peak_memory_mb, peak_cores, log_bytes, out_bytes, json)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET caller=excluded.caller, kind=excluded.kind, backend=excluded.backend, state=excluded.state,
		title=excluded.title, test=excluded.test, image=excluded.image, gpu=excluded.gpu, cpus=excluded.cpus, memory_mb=excluded.memory_mb,
		command=excluded.command, runner=excluded.runner, created=excluded.created, started=excluded.started, finished=excluded.finished,
		exit_code=excluded.exit_code, error=excluded.error, note=excluded.note, retry_of=excluded.retry_of, retried_as=excluded.retried_as,
		peak_memory_mb=excluded.peak_memory_mb, peak_cores=excluded.peak_cores, log_bytes=excluded.log_bytes, out_bytes=excluded.out_bytes,
		json=excluded.json`,
		r.ID, r.Caller, r.Kind, r.Backend, r.State, r.Title, r.Test, r.Image, r.GPU, r.CPUs, r.MemoryMB, r.Command, r.Runner,
		r.Created, r.Started, r.Finished, exit, r.Error, r.Note, r.RetryOf, r.RetriedAs, r.PeakMemoryMB, r.PeakCores, r.LogBytes, r.OutBytes, r.JSON)
	return err
}

// PutLog keeps the end of a run's log (already redacted by the caller).
func (s *Store) PutLog(id, tail string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.Exec(`INSERT INTO logs (id, tail) VALUES (?, ?) ON CONFLICT(id) DO UPDATE SET tail=excluded.tail`, id, tail)
	return err
}

// Log gives the kept end of a run's log.
func (s *Store) Log(id string) (string, bool) {
	var t string
	err := s.db.QueryRow(`SELECT tail FROM logs WHERE id = ?`, id).Scan(&t)
	return t, err == nil
}

// Query picks runs out of the history. Empty fields don't filter.
type Query struct {
	Caller string // only this caller's runs (set for every caller but the owner and the read key)
	State  string
	Kind   string
	GPU    string
	Text   string // in the title, test, image or command
	InLog  string // in the kept end of the log; never for the read key
	Since  int64
	Until  int64
	Limit  int
	Before string // the id to page from (runs older than it)
}

const cols = `r.id, r.caller, r.kind, r.backend, r.state, r.title, r.test, r.image, r.gpu, r.cpus, r.memory_mb, r.command, r.runner,
	r.created, r.started, r.finished, r.exit_code, r.error, r.note, r.retry_of, r.retried_as, r.peak_memory_mb, r.peak_cores,
	r.log_bytes, r.out_bytes, r.json`

func like(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return "%" + r.Replace(s) + "%"
}

func (q Query) where() (string, []any) {
	var w []string
	var args []any
	add := func(cond string, a ...any) { w = append(w, cond); args = append(args, a...) }
	if q.Caller != "" {
		add("r.caller = ?", q.Caller)
	}
	if q.State != "" {
		add("r.state = ?", q.State)
	}
	if q.Kind != "" {
		add("r.kind = ?", q.Kind)
	}
	if q.GPU != "" {
		add("r.gpu = ?", q.GPU)
	}
	if q.Since > 0 {
		add("r.created >= ?", q.Since)
	}
	if q.Until > 0 {
		add("r.created < ?", q.Until)
	}
	if q.Text != "" {
		l := like(q.Text)
		add(`(r.title LIKE ? ESCAPE '\' OR r.test LIKE ? ESCAPE '\' OR r.image LIKE ? ESCAPE '\' OR r.command LIKE ? ESCAPE '\' OR r.id = ?)`, l, l, l, l, q.Text)
	}
	if q.InLog != "" {
		add(`r.id IN (SELECT id FROM logs WHERE tail LIKE ? ESCAPE '\')`, like(q.InLog))
	}
	if q.Before != "" {
		add("(r.created, r.id) < (SELECT created, id FROM runs WHERE id = ?)", q.Before)
	}
	if len(w) == 0 {
		return "", args
	}
	return " WHERE " + strings.Join(w, " AND "), args
}

// Search lists runs, newest first.
func (s *Store) Search(q Query) ([]Row, error) {
	if q.Limit <= 0 || q.Limit > 500 {
		q.Limit = 100
	}
	where, args := q.where()
	rows, err := s.db.Query(`SELECT `+cols+` FROM runs r`+where+` ORDER BY r.created DESC, r.id DESC LIMIT ?`, append(args, q.Limit)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Row{}
	for rows.Next() {
		var r Row
		var exit sql.NullInt64
		if err := rows.Scan(&r.ID, &r.Caller, &r.Kind, &r.Backend, &r.State, &r.Title, &r.Test, &r.Image, &r.GPU, &r.CPUs, &r.MemoryMB,
			&r.Command, &r.Runner, &r.Created, &r.Started, &r.Finished, &exit, &r.Error, &r.Note, &r.RetryOf, &r.RetriedAs,
			&r.PeakMemoryMB, &r.PeakCores, &r.LogBytes, &r.OutBytes, &r.JSON); err != nil {
			return nil, err
		}
		if exit.Valid {
			e := int(exit.Int64)
			r.ExitCode = &e
		}
		var extra struct {
			GPUReason string `json:"gpu_reason"`
			Node      string `json:"node"`
		}
		if json.Unmarshal([]byte(r.JSON), &extra) == nil {
			r.GPUReason, r.Node = extra.GPUReason, extra.Node
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Get gives one run from the history.
func (s *Store) Get(id string) (Row, bool) {
	rs, err := s.Search(Query{Text: id, Limit: 500})
	if err != nil {
		return Row{}, false
	}
	for _, r := range rs {
		if r.ID == id {
			return r, true
		}
	}
	return Row{}, false
}

// Stat is a roll-up for one caller.
type Stat struct {
	Caller     string         `json:"caller"`
	Runs       int            `json:"runs"`
	States     map[string]int `json:"states"`
	GPURuns    int            `json:"gpu_runs"`
	Retries    int            `json:"gpu_retries"`
	CPUMinutes float64        `json:"cpu_minutes"` // CPUs asked for × minutes run
	AvgSeconds float64        `json:"avg_seconds"`
}

// Stats rolls up the history per caller, over the same filters as Search.
func (s *Store) Stats(q Query) ([]Stat, error) {
	where, args := q.where()
	rows, err := s.db.Query(`SELECT r.caller, r.state, COUNT(*), SUM(CASE WHEN r.gpu != '' THEN 1 ELSE 0 END),
		SUM(CASE WHEN r.retry_of != '' THEN 1 ELSE 0 END),
		COALESCE(SUM(CASE WHEN r.finished > r.started AND r.started > 0 THEN r.cpus * (r.finished - r.started) / 60.0 ELSE 0 END), 0),
		COALESCE(SUM(CASE WHEN r.finished > r.started AND r.started > 0 THEN r.finished - r.started ELSE 0 END), 0),
		SUM(CASE WHEN r.finished > r.started AND r.started > 0 THEN 1 ELSE 0 END)
		FROM runs r`+where+` GROUP BY r.caller, r.state ORDER BY r.caller`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	by := map[string]*Stat{}
	secs := map[string][2]float64{}
	var order []string
	for rows.Next() {
		var caller, state string
		var n, gpu, retries, timed int
		var cpuMin, sec float64
		if err := rows.Scan(&caller, &state, &n, &gpu, &retries, &cpuMin, &sec, &timed); err != nil {
			return nil, err
		}
		st := by[caller]
		if st == nil {
			st = &Stat{Caller: caller, States: map[string]int{}}
			by[caller] = st
			order = append(order, caller)
		}
		st.Runs += n
		st.States[state] += n
		st.GPURuns += gpu
		st.Retries += retries
		st.CPUMinutes += cpuMin
		x := secs[caller]
		secs[caller] = [2]float64{x[0] + sec, x[1] + float64(timed)}
	}
	out := []Stat{}
	for _, c := range order {
		st := by[c]
		if x := secs[c]; x[1] > 0 {
			st.AvgSeconds = x[0] / x[1]
		}
		out = append(out, *st)
	}
	return out, rows.Err()
}
