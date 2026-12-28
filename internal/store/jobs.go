package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// The states of a job.
const (
	Running   = "running"
	Succeeded = "succeeded"
	Failed    = "failed"
	Cancelled = "cancelled"
)

// Job is one thing done to an environment: a deployment, a stop or a removal.
type Job struct {
	ID                int64
	Env               string // the environment's name
	Action            string
	Status            string
	Problem           string // why it failed
	Cause             string // why BranchBox did it on its own; empty for a click
	Started, Finished time.Time
}

func scanJob(scan func(...any) error) (*Job, error) {
	j, started, finished := &Job{}, int64(0), int64(0)
	err := scan(&j.ID, &j.Env, &j.Action, &j.Status, &j.Problem, &j.Cause, &started, &finished)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	j.Started = time.Unix(started, 0)
	if finished > 0 {
		j.Finished = time.Unix(finished, 0)
	}
	return j, err
}

const jobColumns = "id, env, action, status, problem, cause, started, finished"

// StartJob records a running job and returns its ID.
func (s *Store) StartJob(ctx context.Context, repo, env, action, cause string) (int64, error) {
	res, err := s.db.ExecContext(ctx, "INSERT INTO jobs (repo, env, action, cause, status, started) VALUES (?, ?, ?, ?, ?, ?)",
		repo, env, action, cause, Running, time.Now().Unix())
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (s *Store) FinishJob(ctx context.Context, id int64, status, problem string) error {
	return s.one(ErrNotFound, ctx, "UPDATE jobs SET status = ?, problem = ?, finished = ? WHERE id = ?", status, problem, time.Now().Unix(), id)
}

// InterruptJobs marks what was running when BranchBox stopped.
func (s *Store) InterruptJobs(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, "UPDATE jobs SET status = ?, problem = 'BranchBox was stopped in the meantime.', finished = ? WHERE status = ?",
		Failed, time.Now().Unix(), Running)
	return err
}

// Job returns ErrNotFound for an unknown ID.
func (s *Store) Job(ctx context.Context, id int64) (*Job, error) {
	return scanJob(s.db.QueryRowContext(ctx, "SELECT "+jobColumns+" FROM jobs WHERE id = ?", id).Scan)
}

// Jobs lists the jobs of an environment, the newest first.
func (s *Store) Jobs(ctx context.Context, env string) ([]*Job, error) {
	return s.jobs(ctx, "env", env)
}

// RepoJobs lists the jobs of all environments of a repository.
func (s *Store) RepoJobs(ctx context.Context, repo string) ([]*Job, error) {
	return s.jobs(ctx, "repo", repo)
}

func (s *Store) jobs(ctx context.Context, column, value string) ([]*Job, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+jobColumns+" FROM jobs WHERE "+column+" = ? ORDER BY id DESC", value)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Job
	for rows.Next() {
		j, err := scanJob(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

func (s *Store) DeleteJob(ctx context.Context, id int64) error {
	return s.one(ErrNotFound, ctx, "DELETE FROM jobs WHERE id = ?", id)
}

// SetAutoDeploy chooses whether pushes update an environment.
func (s *Store) SetAutoDeploy(ctx context.Context, env string, on bool) error {
	query := "DELETE FROM auto_deploy WHERE env = ?"
	if on {
		query = "INSERT INTO auto_deploy (env) VALUES (?) ON CONFLICT DO NOTHING"
	}
	_, err := s.db.ExecContext(ctx, query, env)
	return err
}

// AutoDeploy reports whether pushes update an environment. They do not unless
// the user chose it.
func (s *Store) AutoDeploy(ctx context.Context, env string) (bool, error) {
	var on bool
	err := s.db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM auto_deploy WHERE env = ?)", env).Scan(&on)
	return on, err
}
