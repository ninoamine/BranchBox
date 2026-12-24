package box

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// dumpMagic starts every file written by pg_dump -Fc.
const dumpMagic = "PGDMP"

// dumpPath is where the data of a repository is kept: outside of it, so that it
// cannot be committed.
func (m *Manager) dumpPath(r *repo) string {
	sum := sha256.Sum256([]byte(r.gitDir))
	return filepath.Join(m.home, "data", hex.EncodeToString(sum[:])[:16]+".dump")
}

// dumpID tells one loaded dump from the next. It is "" when there is none.
func dumpID(path string) (string, error) {
	fi, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return fi.ModTime().UTC().Format(time.RFC3339Nano), nil
}

// LoadData keeps a copy of a PostgreSQL dump, which the databases of new
// environments then start with.
func (m *Manager) LoadData(ctx context.Context, file string) error {
	r, err := openRepo(ctx)
	if err != nil {
		return err
	}
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	in := bufio.NewReader(f)
	if head, _ := in.Peek(len(dumpMagic)); string(head) != dumpMagic {
		return fmt.Errorf("%s is not a PostgreSQL dump in the custom format; create one with: pg_dump -Fc <database> > my.dump", file)
	}
	path := m.dumpPath(r)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	// An environment that is starting keeps reading the dump this replaces.
	tmp, err := os.CreateTemp(filepath.Dir(path), "load-*") // readable by the user only
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = io.Copy(tmp, in)
	if err := errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	fmt.Fprintf(m.out, "Loaded %s. New branches start with this data; for a branch that exists, run: branchbox up <branch> --fresh\n", file)
	return nil
}

// RemoveData makes new environments start empty again.
func (m *Manager) RemoveData(ctx context.Context) error {
	r, err := openRepo(ctx)
	if err != nil {
		return err
	}
	err = os.Remove(m.dumpPath(r))
	if errors.Is(err, fs.ErrNotExist) {
		return errors.New("no data is loaded for this repository")
	}
	if err != nil {
		return err
	}
	fmt.Fprintln(m.out, "Removed the data. New branches start empty; branches that exist keep their databases.")
	return nil
}

// Both scripts run in the database's container and read the settings of the
// official image. They connect over TCP, because while the image sets up a new
// database it runs a temporary server that only answers on the Unix socket.
const (
	pgReady   = `pg_isready -q -h 127.0.0.1`
	pgRestore = `
val() { eval "v=\${$1:-} f=\${$1_FILE:-}"; if [ -z "$v" ] && [ -n "$f" ]; then v=$(cat "$f"); fi; printf %s "$v"; }
user=$(val POSTGRES_USER); user=${user:-postgres}
db=$(val POSTGRES_DB); db=${db:-$user}
PGPASSWORD=$(val POSTGRES_PASSWORD); export PGPASSWORD
exec pg_restore -h 127.0.0.1 -U "$user" -d "$db" --single-transaction --exit-on-error \
  --clean --if-exists --no-owner --no-privileges --no-subscriptions`
)

// fill restores the dump into the first PostgreSQL among the databases, which
// must be running. It reports whether there was one. When it fails, the
// database is as it was.
func (m *Manager) fill(ctx context.Context, s *state, cfg *Config, dump string) (bool, error) {
	cs, err := containers(ctx, s.project())
	if err != nil {
		return false, err
	}
	service, id := "", ""
	for _, db := range cfg.Databases {
		for _, c := range cs {
			if c.Service != db || id != "" {
				continue
			}
			if c.State != "running" {
				return false, m.explain(ctx, s, fmt.Errorf("%s stopped while starting", db))
			}
			if _, err := docker(ctx, "exec", c.ID, "sh", "-c", "command -v pg_restore"); err == nil {
				service, id = db, c.ID
			}
		}
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	if id == "" {
		return false, nil
	}
	m.logf("Loading data into %s", service)
	deadline := time.Now().Add(cfg.Timeout)
	for {
		_, err := docker(ctx, "exec", id, "sh", "-c", pgReady)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			return false, m.explain(ctx, s, fmt.Errorf("%s accepted no connections within %s", service, cfg.Timeout))
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	f, err := os.Open(dump)
	if err != nil {
		return false, err
	}
	defer f.Close()
	if _, err := outputIn(ctx, f, "", "docker", "exec", "-i", id, "sh", "-c", pgRestore); err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		return false, fmt.Errorf("the loaded data does not fit the database %q; load another dump with branchbox data load, or start empty after branchbox data remove:\n%w", service, err)
	}
	return true, nil
}
