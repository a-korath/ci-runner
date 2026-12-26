// Package store records what ci-runnerd intended for each runner.
// The state machine is defined in docs/adr/0001-job-state-machine.md.
package store

import (
	"context"
	"database/sql"
	_ "embed"
	"fmt"
	"time"

	_ "modernc.org/sqlite"
)

//go:embed schema.sql
var schema string

type State string

const (
	Pending State = "pending"
	Idle    State = "idle"
	Busy    State = "busy"
	Done    State = "done"
	Failed  State = "failed"
)

// Reason says why a runner Failed.
type Reason string

const (
	ReasonStartError       Reason = "start_error"
	ReasonTimeout          Reason = "timeout"
	ReasonOrphaned         Reason = "orphaned"
	ReasonExitedWithoutJob Reason = "exited_without_job"
)

// Runner is a live runner's row. Fields not known yet are zero.
type Runner struct {
	Name           string
	State          State
	GitHubRunnerID int64
	Job            Job
	CreatedAt      time.Time
	StartedAt      time.Time // when GitHub gave it a job
	UpdatedAt      time.Time
}

type Job struct {
	ID       string
	Repo     string
	Workflow string
}

// Store is safe for concurrent use.
type Store struct {
	db *sql.DB
}

// Open opens the database at path, creating it if needed.
func Open(ctx context.Context, path string) (*Store, error) {
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if err != nil {
		return nil, fmt.Errorf("open store: %w", err)
	}
	if _, err := db.ExecContext(ctx, schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("apply schema: %w", err)
	}
	return &Store{db: db}, nil
}

func (s *Store) Close() error { return s.db.Close() }

// Insert records a new Pending runner. Call it before starting the container.
func (s *Store) Insert(ctx context.Context, name string) error {
	now := time.Now().UnixMilli()
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO runners (name, state, created_at, updated_at) VALUES (?, ?, ?, ?)`,
		name, Pending, now, now)
	if err != nil {
		return fmt.Errorf("insert runner %s: %w", name, err)
	}
	return nil
}

// SetGitHubRunnerID records the ID needed to delete the runner from GitHub.
func (s *Store) SetGitHubRunnerID(ctx context.Context, name string, id int64) error {
	ok, err := s.update(ctx, `UPDATE runners SET github_runner_id=?, updated_at=? WHERE name=?`,
		id, time.Now().UnixMilli(), name)
	if err == nil && !ok {
		err = sql.ErrNoRows
	}
	if err != nil {
		return fmt.Errorf("set GitHub ID of runner %s: %w", name, err)
	}
	return nil
}

// The Mark methods are the only way to change a runner's state, one per move
// the state machine allows. Each is a compare-and-swap: it returns false if
// the runner was not in the expected state, which means someone else got there
// first. Callers treat false as a harmless no-op.

// MarkIdle moves a runner from Pending to Idle.
func (s *Store) MarkIdle(ctx context.Context, name string) (bool, error) {
	ok, err := s.update(ctx, `UPDATE runners SET state=?, updated_at=? WHERE name=? AND state=?`,
		Idle, time.Now().UnixMilli(), name, Pending)
	if err != nil {
		return false, fmt.Errorf("mark runner %s idle: %w", name, err)
	}
	return ok, nil
}

// MarkBusy moves a runner from Idle to Busy and records its job in the same
// write. The times come from GitHub, because its messages can arrive long
// after the event. A zero time means now.
func (s *Store) MarkBusy(ctx context.Context, name string, job Job, startedAt time.Time) (bool, error) {
	now := time.Now()
	if startedAt.IsZero() {
		startedAt = now
	}
	ok, err := s.update(ctx, `
		UPDATE runners SET state=?, job_id=?, repo=?, workflow=?, started_at=?, updated_at=?
		WHERE name=? AND state=?`,
		Busy, job.ID, job.Repo, job.Workflow, startedAt.UnixMilli(), now.UnixMilli(), name, Idle)
	if err != nil {
		return false, fmt.Errorf("mark runner %s busy: %w", name, err)
	}
	return ok, nil
}

// MarkDone moves a runner from Busy to Done. A zero finishedAt means now.
func (s *Store) MarkDone(ctx context.Context, name string, finishedAt time.Time) (bool, error) {
	now := time.Now()
	if finishedAt.IsZero() {
		finishedAt = now
	}
	ok, err := s.update(ctx, `UPDATE runners SET state=?, finished_at=?, updated_at=? WHERE name=? AND state=?`,
		Done, finishedAt.UnixMilli(), now.UnixMilli(), name, Busy)
	if err != nil {
		return false, fmt.Errorf("mark runner %s done: %w", name, err)
	}
	return ok, nil
}

// MarkFailed moves a runner to Failed from the live state the caller saw it in.
// If the runner has since moved on, nothing changes. A finished runner never
// changes, whatever from is.
func (s *Store) MarkFailed(ctx context.Context, name string, from State, reason Reason) (bool, error) {
	now := time.Now().UnixMilli()
	ok, err := s.update(ctx, `
		UPDATE runners SET state=?, reason=?, finished_at=?, updated_at=?
		WHERE name=? AND state=? AND state IN ('pending', 'idle', 'busy')`,
		Failed, reason, now, now, name, from)
	if err != nil {
		return false, fmt.Errorf("mark runner %s failed: %w", name, err)
	}
	return ok, nil
}

// update reports whether the statement changed a row.
func (s *Store) update(ctx context.Context, query string, args ...any) (bool, error) {
	res, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// Live returns every runner that is not Done or Failed, oldest first.
func (s *Store) Live(ctx context.Context) ([]Runner, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT name, state, COALESCE(github_runner_id, 0),
		       COALESCE(job_id, ''), COALESCE(repo, ''), COALESCE(workflow, ''),
		       created_at, started_at, updated_at
		FROM runners
		WHERE state IN ('pending', 'idle', 'busy')
		ORDER BY created_at, name`)
	if err != nil {
		return nil, fmt.Errorf("list live runners: %w", err)
	}
	defer rows.Close()

	var runners []Runner
	for rows.Next() {
		var r Runner
		var created, updated int64
		var started sql.NullInt64
		if err := rows.Scan(&r.Name, &r.State, &r.GitHubRunnerID,
			&r.Job.ID, &r.Job.Repo, &r.Job.Workflow, &created, &started, &updated); err != nil {
			return nil, fmt.Errorf("list live runners: %w", err)
		}
		r.CreatedAt, r.UpdatedAt = time.UnixMilli(created), time.UnixMilli(updated)
		if started.Valid {
			r.StartedAt = time.UnixMilli(started.Int64)
		}
		runners = append(runners, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list live runners: %w", err)
	}
	return runners, nil
}
