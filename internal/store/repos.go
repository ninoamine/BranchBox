package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Repo is a connected repository. Token and Settings are encrypted, and nil
// when there are none.
type Repo struct {
	Name, URL       string
	Token, Settings []byte
	Fetched         time.Time // the last success; zero before the first one
	Problem         string    // why the last fetch failed, if it did
}

const repoColumns = "name, url, token, settings, fetched, problem"

func scanRepo(scan func(...any) error) (*Repo, error) {
	r, fetched := &Repo{}, int64(0)
	err := scan(&r.Name, &r.URL, &r.Token, &r.Settings, &fetched, &r.Problem)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if fetched > 0 {
		r.Fetched = time.Unix(fetched, 0)
	}
	return r, err
}

// Repos lists the repositories by name.
func (s *Store) Repos(ctx context.Context) ([]*Repo, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+repoColumns+" FROM repos ORDER BY name")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Repo
	for rows.Next() {
		r, err := scanRepo(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Repo returns ErrNotFound for an unknown name.
func (s *Store) Repo(ctx context.Context, name string) (*Repo, error) {
	return scanRepo(s.db.QueryRowContext(ctx, "SELECT "+repoColumns+" FROM repos WHERE name = ?", name).Scan)
}

// AddRepo returns ErrExists when the name is taken.
func (s *Store) AddRepo(ctx context.Context, r *Repo) error {
	return s.one(ErrExists, ctx, "INSERT INTO repos (name, url, token, settings) VALUES (?, ?, ?, ?) ON CONFLICT DO NOTHING",
		r.Name, r.URL, r.Token, r.Settings)
}

func (s *Store) SetToken(ctx context.Context, name string, token []byte) error {
	return s.one(ErrNotFound, ctx, "UPDATE repos SET token = ? WHERE name = ?", token, name)
}

func (s *Store) SetSettings(ctx context.Context, name string, settings []byte) error {
	return s.one(ErrNotFound, ctx, "UPDATE repos SET settings = ? WHERE name = ?", settings, name)
}

// SetFetched records the outcome of a fetch; problem is empty for a success.
func (s *Store) SetFetched(ctx context.Context, name string, at time.Time, problem string) error {
	if problem != "" {
		return s.one(ErrNotFound, ctx, "UPDATE repos SET problem = ? WHERE name = ?", problem, name)
	}
	return s.one(ErrNotFound, ctx, "UPDATE repos SET fetched = ?, problem = '' WHERE name = ?", at.Unix(), name)
}

func (s *Store) DeleteRepo(ctx context.Context, name string) error {
	return s.one(ErrNotFound, ctx, "DELETE FROM repos WHERE name = ?", name)
}

// one runs a statement and returns none if it changed no row.
func (s *Store) one(none error, ctx context.Context, query string, args ...any) error {
	res, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return errors.Join(none, err)
	}
	return nil
}
