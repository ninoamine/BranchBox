package box

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// dumpMagic starts every file written by pg_dump -Fc.
const dumpMagic = "PGDMP"

// dumpPath is the environment's own copy of the dump given with --data or taken
// with --from. It is outside the repository, so it cannot be committed, and
// --fresh restores it again even if the original file or branch is gone.
func (m *Manager) dumpPath(s *state) string { return filepath.Join(m.dir(s.Name), "data.dump") }

// copyDump checks that file is a dump and copies it to a temporary file next to
// the environment's own, which the caller renames or removes.
func (m *Manager) copyDump(s *state, file string) (string, error) {
	f, err := os.Open(file)
	if err != nil {
		return "", err
	}
	defer f.Close()
	in := bufio.NewReader(f)
	if err := CheckDump(in, file); err != nil {
		return "", err
	}
	return m.tempDump(s, func(w io.Writer) error {
		_, err := io.Copy(w, in)
		return err
	})
}

// CheckDump looks at the start of a file, which is named in the error, to tell
// whether it is a dump that can be restored.
func CheckDump(in *bufio.Reader, file string) error {
	if head, _ := in.Peek(len(dumpMagic)); string(head) != dumpMagic {
		return fmt.Errorf("%s is not a PostgreSQL dump in the custom format; create one with: pg_dump -Fc <database> > my.dump", file)
	}
	return nil
}

func (m *Manager) tempDump(s *state, write func(io.Writer) error) (string, error) {
	tmp, err := os.CreateTemp(m.dir(s.Name), "data-*") // readable by the user only
	if err != nil {
		return "", err
	}
	if err := errors.Join(write(tmp), tmp.Close()); err != nil {
		os.Remove(tmp.Name())
		return "", err
	}
	return tmp.Name(), nil
}

// dumpBranch dumps the PostgreSQL database of another running branch to a
// temporary file, like copyDump. The other branch is only read, and it is not
// locked: pg_dump sees one consistent snapshot, and two branches copied from
// each other at the same time must not wait for each other.
func (m *Manager) dumpBranch(ctx context.Context, s *state, r *repo, from string) (string, error) {
	src, err := m.lookup(from)
	if err != nil {
		return "", err
	}
	if src.Name == s.Name {
		return "", fmt.Errorf("the data must come from another branch than %s itself", s.Branch)
	}
	if src.GitDir != r.gitDir {
		return "", fmt.Errorf("%s belongs to another repository: %s", from, filepath.Dir(src.GitDir))
	}
	db, err := m.postgres(ctx, src, r, from)
	if err != nil {
		return "", err
	}
	m.logf("Copying %s of %s", db.Service, from)
	return m.tempDump(s, func(w io.Writer) error { return dump(ctx, db, from, w) })
}

// postgres finds the running PostgreSQL of an environment to copy it; from is
// what the user calls the environment.
func (m *Manager) postgres(ctx context.Context, src *state, r *repo, from string) (*container, error) {
	if src.Empty {
		return nil, fmt.Errorf("the databases of %s are not set up yet; %s", from, m.advice("run this first: branchbox up "+from, "deploy it first"))
	}
	cfg, err := r.config(ctx, filepath.Join(m.dir(src.Name), "src"))
	if err != nil {
		return nil, err
	}
	db, err := findPostgres(ctx, src, cfg)
	if stopped := (stoppedError{}); errors.As(err, &stopped) {
		return nil, fmt.Errorf("%s of %s is not running; %s", stopped.service, from, m.advice("start it with: branchbox up "+from, "deploy it first"))
	}
	if err != nil {
		return nil, fmt.Errorf("%s cannot be copied: %w", from, err)
	}
	return db, nil
}

func dump(ctx context.Context, db *container, from string, w io.Writer) error {
	if err := stream(ctx, nil, w, "", "docker", "exec", db.ID, "sh", "-c", pgDump); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("could not copy %s of %s: %w", db.Service, from, err)
	}
	return nil
}

// stoppedError reports a database without a running container.
type stoppedError struct{ service string }

func (e stoppedError) Error() string { return e.service + " is not running" }

// findPostgres returns the container of the first PostgreSQL among the databases.
func findPostgres(ctx context.Context, s *state, cfg *Config) (*container, error) {
	cs, err := containers(ctx, s.project())
	if err != nil {
		return nil, err
	}
	for _, db := range cfg.Databases {
		i := slices.IndexFunc(cs, func(c container) bool { return c.Service == db && c.State == "running" })
		if i < 0 {
			return nil, stoppedError{db}
		}
		if _, err := docker(ctx, "exec", cs[i].ID, "sh", "-c", "command -v pg_restore"); err == nil {
			return &cs[i], nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	return nil, fmt.Errorf("%s lists no PostgreSQL under databases", ConfigFile)
}

// The scripts run in the database's container and read the settings of the
// official image. They connect over TCP, because while the image sets up a new
// database it runs a temporary server that only answers on the Unix socket.
const (
	pgReady = `pg_isready -q -h 127.0.0.1`
	pgLogin = `
val() { eval "v=\${$1:-} f=\${$1_FILE:-}"; if [ -z "$v" ] && [ -n "$f" ]; then v=$(cat "$f"); fi; printf %s "$v"; }
user=$(val POSTGRES_USER); user=${user:-postgres}
db=$(val POSTGRES_DB); db=${db:-$user}
PGPASSWORD=$(val POSTGRES_PASSWORD); export PGPASSWORD
`
	pgDump    = pgLogin + `exec pg_dump -h 127.0.0.1 -U "$user" -Fc "$db"`
	pgRestore = pgLogin + `exec pg_restore -h 127.0.0.1 -U "$user" -d "$db" --single-transaction --exit-on-error \
  --clean --if-exists --no-owner --no-privileges --no-subscriptions`
)

// fill restores the dump into the first PostgreSQL among the databases, which
// must be running. When it fails, the database is as it was.
func (m *Manager) fill(ctx context.Context, s *state, cfg *Config) error {
	db, err := findPostgres(ctx, s, cfg)
	if stopped := (stoppedError{}); errors.As(err, &stopped) {
		return m.explain(ctx, s, fmt.Errorf("%s stopped while starting", stopped.service))
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return fmt.Errorf("%s cannot be loaded: %w", s.Data, err)
	}
	service, id := db.Service, db.ID
	m.logf("Loading %s into %s", s.Data, service)
	deadline := time.Now().Add(cfg.Timeout)
	for {
		_, err := docker(ctx, "exec", id, "sh", "-c", pgReady)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			return m.explain(ctx, s, fmt.Errorf("%s accepted no connections within %s", service, cfg.Timeout))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	f, err := os.Open(m.dumpPath(s))
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := outputIn(ctx, f, "", "docker", "exec", "-i", id, "sh", "-c", pgRestore); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("could not load %s into %s: %w\n%s", s.Data, service, err,
			m.advice("Try another dump: branchbox up "+s.Branch+" --data <file>", "Start over with other data."))
	}
	return nil
}
