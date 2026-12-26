package box

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"

	"golang.org/x/term"
)

// LogsOptions are the options of Logs.
type LogsOptions struct {
	Service string // one service only; default: all
	Follow  bool   // keep printing new lines until interrupted
	Tail    string // the number of last lines per service; default: all
}

// ExitError reports the exit code of a command that Exec ran. The command has
// already printed what went wrong.
type ExitError struct{ Code int }

func (e ExitError) Error() string { return fmt.Sprintf("the command exited with code %d", e.Code) }

// Logs prints what the environment's services wrote, also when they stopped.
// Like Exec, it takes no lock, so that it works while the branch is starting.
func (m *Manager) Logs(ctx context.Context, branch string, o LogsOptions) error {
	s, cs, err := m.services(ctx, branch, o.Service)
	if err != nil {
		return err
	}
	// The project's labels are enough for Compose to find the containers. Its
	// file is given so that it does not look for one in the parent folders.
	args := []string{"compose", "-p", s.project(), "-f", m.composePath(s), "logs"}
	if o.Follow {
		args = append(args, "--follow")
	}
	if o.Tail != "" {
		args = append(args, "--tail", o.Tail)
	}
	if o.Service != "" {
		args = append(args, cs[0].Service)
	}
	c := command(ctx, m.dir(s.Name), "docker", args...)
	c.Stdout, c.Stderr = m.out, m.log
	if err := c.Run(); err != nil {
		if ctx.Err() != nil {
			if o.Follow {
				return nil // Ctrl-C is how following ends
			}
			return ctx.Err()
		}
		return fmt.Errorf("docker compose logs: %w", err)
	}
	return nil
}

// Exec runs a command in the running container of a service, with a terminal
// if in and the Manager's output are one.
func (m *Manager) Exec(ctx context.Context, branch, service string, in io.Reader, args ...string) error {
	s, cs, err := m.services(ctx, branch, service)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(cs, func(c container) bool { return c.State == "running" })
	if i < 0 {
		return fmt.Errorf("%s of %s is not running (%s); see: branchbox logs %s %s", service, s.Branch, cs[0].Status, s.Branch, service)
	}
	mode := "-i"
	if isTerminal(in) && isTerminal(m.out) {
		mode = "-it"
	}
	c := command(ctx, "", "docker", append([]string{"exec", mode, cs[i].ID}, args...)...)
	c.Stdin, c.Stdout, c.Stderr = in, m.out, m.log
	err = c.Run()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if exit := (*exec.ExitError)(nil); errors.As(err, &exit) && exit.ExitCode() > 0 {
		return ExitError{exit.ExitCode()}
	}
	return err
}

// services returns an environment with the containers of one service, or of all
// with "". There is at least one.
func (m *Manager) services(ctx context.Context, branch, service string) (*state, []container, error) {
	s, err := m.lookup(branch)
	if err != nil {
		return nil, nil, err
	}
	all, err := containers(ctx, s.project())
	if err != nil {
		return nil, nil, err
	}
	if len(all) == 0 {
		return nil, nil, fmt.Errorf("%s has no containers; %s", s.Branch, m.advice("start it with: branchbox up "+s.Branch, "deploy it first"))
	}
	var cs []container
	var names []string
	for _, c := range all {
		if service == "" || c.Service == service {
			cs = append(cs, c)
		}
		names = append(names, c.Service)
	}
	if len(cs) == 0 {
		slices.Sort(names)
		return nil, nil, fmt.Errorf("%s has no container for the service %q, only for: %s", s.Branch, service, strings.Join(slices.Compact(names), ", "))
	}
	return s, cs, nil
}

func isTerminal(v any) bool {
	f, ok := v.(*os.File)
	return ok && term.IsTerminal(int(f.Fd()))
}
