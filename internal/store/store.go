// Package store persists jobs, their event log and idempotency keys in SQLite.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	_ "modernc.org/sqlite" // pure-Go driver, no cgo

	"github.com/grigoscope/payprint/internal/job"
)

// ErrNotFound is returned for unknown jobs.
var ErrNotFound = errors.New("not found")

// Event is one entry of a job's append-only log, also streamed over SSE.
type Event struct {
	JobID string          `json:"job_id"`
	Seq   int64           `json:"seq"`
	Type  string          `json:"type"`
	Data  json.RawMessage `json:"data,omitempty"`
	At    time.Time       `json:"at"`
}

// Store is a SQLite-backed store. Safe for concurrent use.
type Store struct{ db *sql.DB }

const schema = `
CREATE TABLE IF NOT EXISTS jobs (
	id            TEXT PRIMARY KEY,
	state         TEXT NOT NULL,
	data          TEXT NOT NULL,
	funder_secret TEXT NOT NULL DEFAULT '',
	updated_at    TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS jobs_state ON jobs(state);
CREATE TABLE IF NOT EXISTS events (
	job_id TEXT NOT NULL,
	seq    INTEGER NOT NULL,
	type   TEXT NOT NULL,
	data   TEXT NOT NULL,
	at     TEXT NOT NULL,
	PRIMARY KEY (job_id, seq)
);
CREATE TABLE IF NOT EXISTS idempotency (
	key    TEXT PRIMARY KEY,
	job_id TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS files (
	job_id  TEXT PRIMARY KEY,
	gcode   BLOB NOT NULL,
	preview BLOB NOT NULL
);
CREATE TABLE IF NOT EXISTS kv (
	key   TEXT PRIMARY KEY,
	value TEXT NOT NULL
);
`

// Open opens (and migrates) the database file at path.
func Open(path string) (*Store, error) {
	dsn := "file:" + path + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(FULL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// SQLite allows one writer; a single connection keeps it simple and safe.
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return &Store{db: db}, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// CreateJob inserts j. If idemKey is non-empty and was used before, the
// earlier job is returned with created=false and j is not inserted.
func (s *Store) CreateJob(ctx context.Context, j *job.Job, idemKey string, ev Event) (*job.Job, bool, error) {
	return s.CreateJobWithFile(ctx, j, idemKey, ev, nil, nil)
}

// CreateJobWithFile is CreateJob for an uploaded G-code file, stored with
// its preview in the same transaction.
func (s *Store) CreateJobWithFile(ctx context.Context, j *job.Job, idemKey string, ev Event, gcode, preview []byte) (*job.Job, bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, false, err
	}
	defer tx.Rollback() //nolint:errcheck
	if idemKey != "" {
		var id string
		err := tx.QueryRowContext(ctx, `SELECT job_id FROM idempotency WHERE key=?`, idemKey).Scan(&id)
		if err == nil {
			existing, err := getJob(ctx, tx, id)
			return existing, false, err
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, false, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO idempotency(key, job_id) VALUES(?,?)`, idemKey, j.ID); err != nil {
			return nil, false, err
		}
	}
	data, err := json.Marshal(j)
	if err != nil {
		return nil, false, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO jobs(id, state, data, updated_at) VALUES(?,?,?,?)`,
		j.ID, string(j.State), string(data), ts(j.UpdatedAt)); err != nil {
		return nil, false, err
	}
	if gcode != nil {
		if _, err := tx.ExecContext(ctx, `INSERT INTO files(job_id, gcode, preview) VALUES(?,?,?)`, j.ID, gcode, preview); err != nil {
			return nil, false, err
		}
	}
	if _, err := appendEvents(ctx, tx, j.ID, []Event{ev}); err != nil {
		return nil, false, err
	}
	return j, true, tx.Commit()
}

// GCode returns the uploaded G-code of a job.
func (s *Store) GCode(ctx context.Context, jobID string) ([]byte, error) {
	return s.fileColumn(ctx, jobID, "gcode")
}

// Preview returns the toolpath preview (JSON) of a job's G-code.
func (s *Store) Preview(ctx context.Context, jobID string) ([]byte, error) {
	return s.fileColumn(ctx, jobID, "preview")
}

func (s *Store) fileColumn(ctx context.Context, jobID, col string) ([]byte, error) {
	var v []byte
	err := s.db.QueryRowContext(ctx, `SELECT `+col+` FROM files WHERE job_id=?`, jobID).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return v, err
}

// SaveJob updates j and appends events atomically. It returns the stored
// events with their sequence numbers.
func (s *Store) SaveJob(ctx context.Context, j *job.Job, events ...Event) ([]Event, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback() //nolint:errcheck
	data, err := json.Marshal(j)
	if err != nil {
		return nil, err
	}
	res, err := tx.ExecContext(ctx, `UPDATE jobs SET state=?, data=?, updated_at=? WHERE id=?`,
		string(j.State), string(data), ts(j.UpdatedAt), j.ID)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, ErrNotFound
	}
	out, err := appendEvents(ctx, tx, j.ID, events)
	if err != nil {
		return nil, err
	}
	return out, tx.Commit()
}

// GetJob loads a job.
func (s *Store) GetJob(ctx context.Context, id string) (*job.Job, error) {
	return getJob(ctx, s.db, id)
}

// ActiveJobs returns every job that is not closed, for recovery at startup.
func (s *Store) ActiveJobs(ctx context.Context) ([]*job.Job, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT data FROM jobs WHERE state != ? ORDER BY id`, string(job.StateClosed))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*job.Job
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		var j job.Job
		if err := json.Unmarshal([]byte(data), &j); err != nil {
			return nil, err
		}
		out = append(out, &j)
	}
	return out, rows.Err()
}

// JobsUpdatedSince returns the jobs not closed, and the closed ones updated
// at or after since, by id.
func (s *Store) JobsUpdatedSince(ctx context.Context, since time.Time) ([]*job.Job, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT data FROM jobs ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*job.Job
	for rows.Next() {
		var data string
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		var j job.Job
		if err := json.Unmarshal([]byte(data), &j); err != nil {
			return nil, err
		}
		if j.State != job.StateClosed || !j.UpdatedAt.Before(since) {
			out = append(out, &j)
		}
	}
	return out, rows.Err()
}

// DeleteNewJobs deletes jobs still new (priced, no channel, no money) whose
// last update is before cutoff, with their events, files and idempotency
// keys. It returns how many were deleted.
func (s *Store) DeleteNewJobs(ctx context.Context, cutoff time.Time) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback() //nolint:errcheck
	rows, err := tx.QueryContext(ctx, `SELECT id, updated_at FROM jobs WHERE state = ?`, string(job.StateNew))
	if err != nil {
		return 0, err
	}
	var ids []string
	for rows.Next() {
		var id, at string
		if err := rows.Scan(&id, &at); err != nil {
			rows.Close()
			return 0, err
		}
		t, err := time.Parse(time.RFC3339Nano, at)
		if err != nil {
			rows.Close()
			return 0, fmt.Errorf("job %s updated_at %q: %w", id, at, err)
		}
		if t.Before(cutoff) {
			ids = append(ids, id)
		}
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	for _, id := range ids {
		for _, q := range []string{
			`DELETE FROM events WHERE job_id = ?`,
			`DELETE FROM files WHERE job_id = ?`,
			`DELETE FROM idempotency WHERE job_id = ?`,
		} {
			if _, err := tx.ExecContext(ctx, q, id); err != nil {
				return 0, err
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM jobs WHERE id = ? AND state = ?`, id, string(job.StateNew)); err != nil {
			return 0, err
		}
	}
	return len(ids), tx.Commit()
}

// Events returns a job's events with seq > after.
func (s *Store) Events(ctx context.Context, jobID string, after int64) ([]Event, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT seq, type, data, at FROM events WHERE job_id=? AND seq>? ORDER BY seq`, jobID, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		e := Event{JobID: jobID}
		var data, at string
		if err := rows.Scan(&e.Seq, &e.Type, &data, &at); err != nil {
			return nil, err
		}
		if data != "" && data != "null" {
			e.Data = json.RawMessage(data)
		}
		e.At, _ = time.Parse(time.RFC3339Nano, at)
		out = append(out, e)
	}
	return out, rows.Err()
}

// SetFunderSecret stores the demo payer's testnet secret seed. It is never
// returned by the API and never logged. Testnet only.
func (s *Store) SetFunderSecret(ctx context.Context, jobID, secret string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE jobs SET funder_secret=? WHERE id=?`, secret, jobID)
	return err
}

// FunderSecret returns the demo payer's secret seed, or "".
func (s *Store) FunderSecret(ctx context.Context, jobID string) (string, error) {
	var v string
	err := s.db.QueryRowContext(ctx, `SELECT funder_secret FROM jobs WHERE id=?`, jobID).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return v, err
}

// GetKV / SetKV store small server-level values (e.g. uploaded wasm hash).
func (s *Store) GetKV(ctx context.Context, key string) (string, error) {
	var v string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM kv WHERE key=?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return v, err
}

// SetKV upserts a key.
func (s *Store) SetKV(ctx context.Context, key, value string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO kv(key, value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, value)
	return err
}

type querier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func getJob(ctx context.Context, q querier, id string) (*job.Job, error) {
	var data string
	err := q.QueryRowContext(ctx, `SELECT data FROM jobs WHERE id=?`, id).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	var j job.Job
	if err := json.Unmarshal([]byte(data), &j); err != nil {
		return nil, err
	}
	return &j, nil
}

func appendEvents(ctx context.Context, tx *sql.Tx, jobID string, events []Event) ([]Event, error) {
	if len(events) == 0 {
		return nil, nil
	}
	var seq int64
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq),0) FROM events WHERE job_id=?`, jobID).Scan(&seq); err != nil {
		return nil, err
	}
	out := make([]Event, len(events))
	for i, e := range events {
		seq++
		e.JobID, e.Seq = jobID, seq
		if e.At.IsZero() {
			e.At = time.Now().UTC()
		}
		data := string(e.Data)
		if data == "" {
			data = "null"
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO events(job_id, seq, type, data, at) VALUES(?,?,?,?,?)`,
			jobID, seq, e.Type, data, ts(e.At)); err != nil {
			return nil, err
		}
		out[i] = e
	}
	return out, nil
}

func ts(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }
