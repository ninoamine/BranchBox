package box

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// UpOptions are the options of Up. Without Data or From, new databases start
// with what the branch was given before, if anything.
type UpOptions struct {
	Fresh bool   // wipe the databases first
	Data  string // a PostgreSQL dump file for the new databases
	From  string // a running branch whose PostgreSQL database is copied
}

// Up builds and starts the latest local commit of a branch of the repository in
// the current folder.
func (m *Manager) Up(ctx context.Context, branch string, o UpOptions) error {
	r, err := openRepo(ctx, "")
	if err != nil {
		return err
	}
	return m.up(ctx, r, branch, o)
}

func (m *Manager) up(ctx context.Context, r *repo, branch string, o UpOptions) error {
	if o.Data != "" && o.From != "" {
		return errors.New("use either --data or --from, not both")
	}
	commit, err := r.commit(ctx, branch)
	if err != nil {
		return err
	}
	if _, err := docker(ctx, "version", "--format", "{{.Server.Version}}"); err != nil {
		return fmt.Errorf("Docker is not available; is Docker Desktop running? %w", err)
	}
	if err := m.checkPort(ctx); err != nil {
		return err
	}
	name := r.envName(branch)
	unlock, err := m.lock(ctx, "env-"+name)
	if err != nil {
		return err
	}
	defer unlock()

	s, err := m.load(name)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		s, err = &state{Name: name, Prefix: m.prefix, Branch: branch, GitDir: r.gitDir, Empty: true}, nil
	case err != nil:
		return err
	case s.GitDir != r.gitDir || s.Branch != branch:
		return fmt.Errorf("the name %q is taken by the branch %q of %s; %s",
			name, s.Branch, filepath.Dir(s.GitDir), m.advice("remove that one first with: branchbox delete "+s.Name, "delete that one first"))
	}
	if (o.Data != "" || o.From != "") && !o.Fresh && !s.Empty {
		option := "--data " + o.Data
		if o.From != "" {
			option = "--from " + o.From
		}
		return fmt.Errorf("%s already has databases; to replace them with this data: branchbox up %s %s --fresh", branch, branch, option)
	}
	if err := os.MkdirAll(m.dir(name), 0o700); err != nil {
		return err
	}
	dump, source := "", ""
	switch {
	case o.Data != "":
		source = filepath.Base(o.Data)
		dump, err = m.copyDump(s, o.Data)
	case o.From != "":
		source = "the data of " + o.From
		dump, err = m.dumpBranch(ctx, s, r, o.From)
	}
	if err != nil {
		return err
	}
	if dump != "" {
		defer os.Remove(dump) // gone already once it is renamed
	}
	if o.Fresh {
		if err := m.wipe(ctx, s); err != nil {
			return err
		}
	}
	if dump != "" {
		if err := os.Rename(dump, m.dumpPath(s)); err != nil {
			return err
		}
		s.Data = source
	}

	src := filepath.Join(m.dir(name), "src")
	m.logf("Checking out %s at %.7s", branch, commit)
	if b := r.behind(ctx, branch); b != "" {
		m.logf("warning: %s", b)
	}
	s.Commit = commit
	if err := m.save(s); err != nil { // from here on, delete can clean up
		return err
	}
	if err := r.checkout(ctx, src, branch, commit); err != nil {
		return err
	}
	if err := r.copyEnvFile(ctx, src); err != nil {
		return err
	}
	cfg, err := r.config(ctx, src)
	if err != nil {
		return err
	}
	s.Service, s.Port = cfg.Web.Service, cfg.Web.Port
	if err := m.save(s); err != nil {
		return err
	}
	if err := m.prepare(ctx, s, cfg, src); err != nil {
		return err
	}
	if err := m.start(ctx, s, cfg, src); err != nil {
		return err
	}
	s.Ready = true
	if err := m.save(s); err != nil {
		return err
	}
	// Each rebuild leaves the previous image untagged.
	if _, err := docker(ctx, "image", "prune", "-f", "--filter", "label="+projectLabel+"="+s.project()); err != nil {
		m.logf("warning: could not remove old images: %v", err)
	}
	fmt.Fprintf(m.out, "%s is up: %s\n", branch, m.url(name))
	return nil
}

// copyEnvFile brings the .env file along: Git ignores it, so a checkout has none.
func (r *repo) copyEnvFile(ctx context.Context, src string) error {
	if _, err := output(ctx, src, "git", "ls-files", "--error-unmatch", ".env"); err == nil {
		return nil // the branch has its own
	}
	file := filepath.Join(src, ".env")
	if r.bare {
		if r.env == "" {
			return os.RemoveAll(file) // there were settings before
		}
		return os.WriteFile(file, []byte(r.env), 0o600)
	}
	raw, err := os.ReadFile(filepath.Join(r.root, ".env"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return os.WriteFile(file, raw, 0o600)
}

// compose runs docker compose on the environment's isolated project.
func (m *Manager) compose(ctx context.Context, s *state, args ...string) error {
	c := command(ctx, m.dir(s.Name), "docker", append([]string{"compose", "-p", s.project(), "-f", m.composePath(s)}, args...)...)
	c.Stdout, c.Stderr = m.log, m.log
	if err := c.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("docker compose %s: %w", args[0], err)
	}
	return nil
}

func (m *Manager) writeCompose(s *state, f *composeFile) error {
	raw, err := json.MarshalIndent(f.doc, "", "  ")
	if err != nil {
		return err
	}
	// It can hold passwords from .env.
	return os.WriteFile(m.composePath(s), raw, 0o600)
}

// composeConfig resolves the branch's Compose files. Variables come from .env,
// and on the command line from the user's shell too. The server's own ones are
// none of the branch's business, and would win over .env. There is no user whose
// home folder could be meant, so each branch gets an empty one of its own.
func (m *Manager) composeConfig(ctx context.Context, s *state, src string, args []string) (string, error) {
	c := command(ctx, src, "docker", args...)
	if m.gateway != nil {
		c.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + m.homeDir(s)}
		if err := os.MkdirAll(m.homeDir(s), 0o755); err != nil {
			return "", err
		}
	}
	return capture(c)
}

func (m *Manager) homeDir(s *state) string { return filepath.Join(m.dir(s.Name), "home") }

// prepare writes the isolated Compose project and builds its images.
func (m *Manager) prepare(ctx context.Context, s *state, cfg *Config, src string) error {
	args := []string{"compose", "-p", s.project()}
	for _, f := range cfg.Compose {
		args = append(args, "-f", f)
	}
	raw, err := m.composeConfig(ctx, s, src, append(args, "config", "--format", "json"))
	if err != nil {
		if strings.Contains(err.Error(), "required variable") {
			return fmt.Errorf("the Compose file of %s needs a setting: %w\n%s", s.Branch, err,
				m.advice("Add it to the .env file next to the Compose file.", "Add it to the settings of the repository, as in your .env file, and deploy again."))
		}
		return fmt.Errorf("read the Compose file of %s: %w", s.Branch, err)
	}
	f, err := parseCompose(s.project(), []byte(raw))
	if err != nil {
		return err
	}
	if err := f.isolate(cfg, src); err != nil {
		return err
	}
	if m.data != nil {
		if err := m.useHostPaths(f, src, m.homeDir(s)); err != nil {
			return err
		}
	}
	if err := m.writeCompose(s, f); err != nil {
		return err
	}
	m.logf("Building")
	if err := m.compose(ctx, s, "build"); err != nil {
		return err
	}
	for _, db := range cfg.Databases {
		image, _ := f.service(db)["image"].(string)
		if _, err := docker(ctx, "image", "inspect", image); err != nil {
			if err := m.compose(ctx, s, "pull", db); err != nil {
				return err
			}
		}
		paths, err := lines(ctx, "image", "inspect", "-f", `{{range $p, $_ := .Config.Volumes}}{{println $p}}{{end}}`, image)
		if err != nil {
			return err
		}
		if len(paths) == 0 {
			paths = knownData(image)
		}
		if !f.persist(db, paths) {
			m.logf("warning: %s has no volume, so its data will not survive branchbox down", db)
		}
	}
	return m.writeCompose(s, f)
}

// start brings the services up in order: databases, data, migrations, app, seed.
func (m *Manager) start(ctx context.Context, s *state, cfg *Config, src string) error {
	fill := s.Empty && s.Data != ""
	if len(cfg.Databases) > 0 && (cfg.Migrate != nil || fill) {
		m.logf("Starting databases")
		if err := m.compose(ctx, s, append([]string{"up", "-d", "--wait"}, cfg.Databases...)...); err != nil {
			return m.explain(ctx, s, err)
		}
	}
	if fill {
		if err := m.fill(ctx, s, cfg); err != nil {
			return err
		}
	}
	if s.Empty {
		s.Empty = false
		if err := m.save(s); err != nil {
			return err
		}
	}
	if c := cfg.Migrate; c != nil {
		m.logf("Running migrations")
		if err := m.compose(ctx, s, "run", "--rm", "-T", "--no-deps", "--entrypoint", "sh", c.Service, "-c", c.Command); err != nil {
			return fmt.Errorf("the migrations failed on %s (their output is above): %w", s.Branch, err)
		}
	}
	m.logf("Starting services")
	if err := m.compose(ctx, s, "up", "-d", "--remove-orphans"); err != nil {
		return m.explain(ctx, s, err)
	}
	if err := m.syncProxy(ctx); err != nil {
		return err
	}
	if err := m.waitReady(ctx, s, cfg); err != nil {
		return m.explain(ctx, s, err)
	}
	if cfg.Seed != nil && !s.Ready && s.Data == "" {
		m.logf("Seeding")
		if err := m.seed(ctx, s, cfg.Seed, src); err != nil {
			return fmt.Errorf("the seed failed; after fixing it, %s: %w", m.advice("start again with --fresh", "start over with new data"), err)
		}
	}
	return nil
}

func (m *Manager) seed(ctx context.Context, s *state, c *Command, src string) error {
	var in io.Reader
	if c.File != "" {
		f, err := os.Open(filepath.Join(src, c.File))
		if err != nil {
			return err
		}
		defer f.Close()
		in = f
	}
	cs, err := containers(ctx, s.project())
	if err != nil {
		return err
	}
	for _, k := range cs {
		if k.Service == c.Service {
			_, err := outputIn(ctx, in, "", "docker", "exec", "-i", k.ID, "sh", "-c", c.Command)
			return err
		}
	}
	return fmt.Errorf("the service %q is not running", c.Service)
}

// waitReady returns once the app answers. An app that migrates its database
// when it starts, and fails, shows up here as a container that stopped.
func (m *Manager) waitReady(ctx context.Context, s *state, cfg *Config) error {
	m.logf("Waiting for %s to answer", cfg.Web.Service)
	deadline := time.Now().Add(cfg.Timeout)
	last := 0
	for {
		cs, err := containers(ctx, s.project())
		if err != nil {
			return err
		}
		c := webContainer(cs, s)
		if c == nil || c.State == "exited" || c.State == "dead" {
			return fmt.Errorf("%s stopped while starting", cfg.Web.Service)
		}
		if c.State == "running" {
			path := cfg.Web.Health
			if path == "" {
				path = "/"
			}
			last = m.probe(ctx, route{s.Name, c.Name, cfg.Web.Port, nil}, path)
			// Without a health path any answer will do, even a 404.
			if last > 0 && (cfg.Web.Health == "" || last < 400) {
				return nil
			}
		}
		if time.Now().After(deadline) {
			if last > 0 {
				return fmt.Errorf("%s still answers %s with status %d after %s", cfg.Web.Service, cfg.Web.Health, last, cfg.Timeout)
			}
			return fmt.Errorf("%s did not answer on port %d within %s", cfg.Web.Service, cfg.Web.Port, cfg.Timeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// explain prints the logs of the services that failed, or of the app when
// none did, and says how to go on.
func (m *Manager) explain(ctx context.Context, s *state, cause error) error {
	if ctx.Err() != nil {
		return cause
	}
	cs, err := containers(ctx, s.project())
	if err != nil {
		return cause
	}
	var show []container
	for _, c := range cs {
		if c.failed() || strings.Contains(c.Status, "(unhealthy)") {
			show = append(show, c)
		}
	}
	if w := webContainer(cs, s); len(show) == 0 && w != nil {
		show = append(show, *w)
	}
	for _, c := range show {
		m.logf("\n--- last logs of %s (%s) ---", c.Service, c.Status)
		l := command(ctx, "", "docker", "logs", "--tail", "50", c.ID)
		l.Stdout, l.Stderr = m.log, m.log
		_ = l.Run()
		m.logf("---")
	}
	return fmt.Errorf("%s did not start: %w\n%s", s.Branch, cause,
		m.advice("Fix the branch, commit, and run: branchbox up "+s.Branch, "Fix the branch, push, and deploy it again."))
}
