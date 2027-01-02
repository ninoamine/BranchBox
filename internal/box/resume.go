package box

import (
	"context"
	"io"
	"path/filepath"
	"slices"
)

// Interrupted lists the environments of a repository that were up and are not
// now, which is how Docker leaves them when the machine restarts. Stop removes
// the containers, so what the user stopped is not among them.
func (s *Server) Interrupted(ctx context.Context, gitDir string) ([]Environment, error) {
	envs, err := s.Environments(ctx, gitDir)
	if err != nil {
		return nil, err
	}
	cs, err := containers(ctx, "")
	if err != nil {
		return nil, err
	}
	var out []Environment
	for _, e := range envs {
		x, err := s.load(e.Name)
		if err != nil {
			return nil, err
		}
		if !x.Ready {
			continue // it never worked
		}
		needed := []string{x.Service}
		if cfg, err := s.configOf(ctx, x); err == nil {
			needed = append(needed, cfg.Databases...)
		}
		if slices.ContainsFunc(cs, func(c container) bool {
			// Others may have done their work, such as migrations.
			return c.Project == x.project() && c.State != "running" && (slices.Contains(needed, c.Service) || c.failed())
		}) {
			out = append(out, e)
		}
	}
	return out, nil
}

// Resume starts the containers of an environment as they were: it builds
// nothing and takes no new commits.
func (s *Server) Resume(ctx context.Context, name string, w io.Writer) error {
	m := s.with(w)
	x, unlock, err := m.find(ctx, name)
	if err != nil {
		return err
	}
	defer unlock()
	cfg, err := m.configOf(ctx, x)
	if err != nil {
		return err
	}
	m.logf("Starting services")
	if err := m.compose(ctx, x, "up", "-d", "--no-build", "--no-recreate"); err != nil {
		return m.explain(ctx, x, err)
	}
	if err := m.syncProxy(ctx); err != nil {
		return err
	}
	if err := m.waitReady(ctx, x, cfg); err != nil {
		return m.explain(ctx, x, err)
	}
	m.logf("%s is up again: %s", x.Branch, m.url(x.Name))
	return nil
}

// configOf reads the branchbox.yml of what a server deployed.
func (m *Manager) configOf(ctx context.Context, x *state) (*Config, error) {
	r := &repo{root: x.GitDir, gitDir: x.GitDir, bare: true}
	return r.config(ctx, filepath.Join(m.dir(x.Name), "src"))
}
