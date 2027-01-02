// Package store keeps the server's own records in one SQLite file.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"time"

	_ "modernc.org/sqlite"
)

var (
	ErrNotFound = errors.New("not found")
	ErrExists   = errors.New("exists already")
)

// migrations run once each, in order. Never change one that was released.
var migrations = []string{
	`CREATE TABLE users (
		id   INTEGER PRIMARY KEY,
		name TEXT NOT NULL UNIQUE COLLATE NOCASE,
		hash TEXT NOT NULL
	);
	CREATE TABLE sessions (
		token   BLOB PRIMARY KEY, -- a hash: the file alone lets nobody in
		user_id INTEGER NOT NULL REFERENCES users ON DELETE CASCADE,
		expires INTEGER NOT NULL
	);`,
	`CREATE TABLE repos (
		name     TEXT PRIMARY KEY,
		url      TEXT NOT NULL,
		token    BLOB, -- encrypted, like the settings
		settings BLOB,
		fetched  INTEGER NOT NULL DEFAULT 0,
		problem  TEXT NOT NULL DEFAULT ''
	);`,
	`CREATE TABLE jobs (
		id       INTEGER PRIMARY KEY AUTOINCREMENT, -- names a log file, so it is never reused
		repo     TEXT NOT NULL,
		env      TEXT NOT NULL,
		action   TEXT NOT NULL,
		status   TEXT NOT NULL,
		problem  TEXT NOT NULL DEFAULT '',
		started  INTEGER NOT NULL,
		finished INTEGER NOT NULL DEFAULT 0
	);
	CREATE INDEX jobs_env ON jobs (env, id);`,
	`ALTER TABLE jobs ADD COLUMN cause TEXT NOT NULL DEFAULT '';`,
	`CREATE TABLE auto_deploy (
		env TEXT PRIMARY KEY -- an environment that pushes update
	);`,
	`CREATE TABLE branch_settings (
		repo     TEXT NOT NULL REFERENCES repos ON DELETE CASCADE,
		branch   TEXT NOT NULL,
		settings BLOB NOT NULL, -- encrypted
		PRIMARY KEY (repo, branch)
	);`,
}

// Store is safe for concurrent use.
type Store struct{ db *sql.DB }

// Open creates the file if needed and brings it up to date.
func Open(ctx context.Context, file string) (*Store, error) {
	// Created first, because SQLite would let others read it.
	f, err := os.OpenFile(file, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	f.Close()
	q := url.Values{"_pragma": {"journal_mode(WAL)", "busy_timeout(5000)", "foreign_keys(1)"}}
	db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", OmitHost: true, Path: file, RawQuery: q.Encode()}).String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // SQLite has one writer; this avoids "database is locked"
	s := &Store{db}
	if err := s.migrate(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("open %s: %w", file, err)
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) migrate(ctx context.Context) error {
	var version int
	if err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version > len(migrations) {
		return errors.New("it was written by a newer version of BranchBox")
	}
	for i := version; i < len(migrations); i++ {
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, fmt.Sprintf("%s; PRAGMA user_version = %d", migrations[i], i+1))
		if err != nil {
			return errors.Join(err, tx.Rollback())
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

// User is an account.
type User struct {
	ID         int64
	Name, Hash string
}

// HasUser reports whether the first account exists.
func (s *Store) HasUser(ctx context.Context) (bool, error) {
	var yes bool
	err := s.db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM users)").Scan(&yes)
	return yes, err
}

// CreateFirstUser returns ErrExists when there is an account already, also when
// two requests arrive at the same time.
func (s *Store) CreateFirstUser(ctx context.Context, name, hash string) (int64, error) {
	res, err := s.db.ExecContext(ctx, "INSERT INTO users (name, hash) SELECT ?, ? WHERE NOT EXISTS (SELECT 1 FROM users)", name, hash)
	if err != nil {
		return 0, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return 0, errors.Join(ErrExists, err)
	}
	return res.LastInsertId()
}

// UserByName returns ErrNotFound for an unknown name.
func (s *Store) UserByName(ctx context.Context, name string) (*User, error) {
	return user(s.db.QueryRowContext(ctx, "SELECT id, name, hash FROM users WHERE name = ?", name))
}

// OnlyUser returns the account, or ErrNotFound before it is created.
func (s *Store) OnlyUser(ctx context.Context) (*User, error) {
	return user(s.db.QueryRowContext(ctx, "SELECT id, name, hash FROM users ORDER BY id LIMIT 1"))
}

// SetPassword also ends the user's sessions, except the one of keep.
func (s *Store) SetPassword(ctx context.Context, userID int64, hash string, keep []byte) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() // does nothing after the commit
	if _, err := tx.ExecContext(ctx, "UPDATE users SET hash = ? WHERE id = ?", hash, userID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM sessions WHERE user_id = ? AND token IS NOT ?", userID, keep); err != nil {
		return err
	}
	return tx.Commit()
}

func user(row *sql.Row) (*User, error) {
	u := &User{}
	err := row.Scan(&u.ID, &u.Name, &u.Hash)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return u, err
}

// CreateSession also forgets the sessions that have expired.
func (s *Store) CreateSession(ctx context.Context, token []byte, userID int64, expires time.Time) error {
	if _, err := s.db.ExecContext(ctx, "DELETE FROM sessions WHERE expires <= ?", time.Now().Unix()); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, "INSERT INTO sessions (token, user_id, expires) VALUES (?, ?, ?)", token, userID, expires.Unix())
	return err
}

// SessionUser returns ErrNotFound for an unknown or expired session.
func (s *Store) SessionUser(ctx context.Context, token []byte) (*User, error) {
	return user(s.db.QueryRowContext(ctx, `SELECT u.id, u.name, u.hash FROM sessions s JOIN users u ON u.id = s.user_id
		WHERE s.token = ? AND s.expires > ?`, token, time.Now().Unix()))
}

func (s *Store) DeleteSession(ctx context.Context, token []byte) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM sessions WHERE token = ?", token)
	return err
}
