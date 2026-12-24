package box

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

// dumpMagic starts every file written by pg_dump -Fc.
const dumpMagic = "PGDMP"

// dumpPath is the environment's own copy of the dump given with --data. It is
// outside the repository, so it cannot be committed, and --fresh restores it
// again even if the original file is gone.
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
	if head, _ := in.Peek(len(dumpMagic)); string(head) != dumpMagic {
		return "", fmt.Errorf("%s is not a PostgreSQL dump in the custom format; create one with: pg_dump -Fc <database> > my.dump", file)
	}
	tmp, err := os.CreateTemp(m.dir(s.Name), "data-*") // readable by the user only
	if err != nil {
		return "", err
	}
	_, err = io.Copy(tmp, in)
	if err := errors.Join(err, tmp.Close()); err != nil {
		os.Remove(tmp.Name())
		return "", err
	}
	return tmp.Name(), nil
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
// must be running. When it fails, the database is as it was.
func (m *Manager) fill(ctx context.Context, s *state, cfg *Config) error {
	cs, err := containers(ctx, s.project())
	if err != nil {
		return err
	}
	service, id := "", ""
	for _, db := range cfg.Databases {
		for _, c := range cs {
			if c.Service != db || id != "" {
				continue
			}
			if c.State != "running" {
				return m.explain(ctx, s, fmt.Errorf("%s stopped while starting", db))
			}
			if _, err := docker(ctx, "exec", c.ID, "sh", "-c", "command -v pg_restore"); err == nil {
				service, id = db, c.ID
			}
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if id == "" {
		return fmt.Errorf("%s cannot be loaded: %s lists no PostgreSQL under databases", s.Data, ConfigFile)
	}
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
		return fmt.Errorf("could not load %s into %s: %w\nTry another dump: branchbox up %s --data <file>", s.Data, service, err, s.Branch)
	}
	return nil
}
