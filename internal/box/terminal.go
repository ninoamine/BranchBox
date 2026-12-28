package box

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/creack/pty"
)

// shell prefers bash, which has a history and completes names.
const shell = "command -v bash >/dev/null && exec bash; exec sh"

// hangUp ends the processes that a terminal leaves behind: Docker lets them run
// when its command line goes away. They share a variable that marks them.
const hangUp = `for p in /proc/[0-9]*; do grep -qs "$1" "$p/environ" && kill -HUP "${p#/proc/}"; done; true`

// ErrNoShell is returned for an image that has nothing but its program.
var ErrNoShell = errors.New("this service has no shell in its image, so a terminal cannot be opened in it")

// Terminal is a shell in the container of a service.
type Terminal struct {
	*os.File  // what is typed and shown
	cmd       *exec.Cmd
	container string
	mark      string
	closed    func()
}

// Terminal opens a shell. It ends when ctx does; the caller closes it.
func (s *Server) Terminal(ctx context.Context, name, service string, cols, rows uint16) (*Terminal, error) {
	_, cs, err := s.services(ctx, name, service)
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(cs, func(c container) bool { return c.State == "running" })
	if i < 0 {
		return nil, fmt.Errorf("%s is not running (%s)", service, cs[0].Status)
	}
	t := &Terminal{container: cs[i].ID, mark: "BRANCHBOX_TERMINAL=" + rand.Text()}
	if _, err := docker(ctx, "exec", t.container, "sh", "-c", "exit 0"); err != nil {
		if strings.Contains(err.Error(), `"sh"`) { // the runtime names the program that it did not find
			return nil, ErrNoShell
		}
		return nil, err
	}
	t.cmd = command(ctx, "", "docker", "exec", "-it", "-e", "TERM=xterm-256color", "-e", t.mark, t.container, "sh", "-c", shell)
	t.File, err = pty.StartWithSize(t.cmd, &pty.Winsize{Cols: cols, Rows: rows})
	if err != nil {
		return nil, err
	}
	s.terminals.Add(1)
	t.closed = s.terminals.Done
	return t, nil
}

// WaitTerminals returns once every terminal is closed.
func (s *Server) WaitTerminals() { s.terminals.Wait() }

// Resize tells the shell how much room there is.
func (t *Terminal) Resize(cols, rows uint16) error {
	return pty.Setsize(t.File, &pty.Winsize{Cols: cols, Rows: rows})
}

// Close ends the shell and what was started from it.
func (t *Terminal) Close() error {
	defer t.closed()
	err := t.File.Close()
	_ = t.cmd.Process.Kill() // it may have ended already
	_ = t.cmd.Wait()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, _ = docker(ctx, "exec", t.container, "sh", "-c", hangUp, "sh", t.mark) // the container may be gone
	return err
}
