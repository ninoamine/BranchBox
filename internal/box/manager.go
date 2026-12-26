// Package box creates, lists and removes per-branch environments.
package box

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"
)

const (
	defaultPort  = 8080
	projectLabel = "com.docker.compose.project"
	serviceLabel = "com.docker.compose.service"
	cliPrefix    = "branchbox-"
)

var anonymousVolume = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Manager runs the commands. Everything it knows about an environment is in
// <home>/envs/<name>: state.json, compose.json and the checkout, src.
type Manager struct {
	home     string
	port     int
	proxy    string // name or ID of the container that branches are reached through
	prefix   string // of the Compose projects
	out, log io.Writer

	// Set when BranchBox runs in a container of its own; see NewServer.
	gateway *Gateway
	data    *mount
}

// state describes one environment.
type state struct {
	Name    string `json:"name"`
	Prefix  string `json:"prefix,omitempty"` // default: cliPrefix
	Branch  string `json:"branch"`
	Commit  string `json:"commit"`
	GitDir  string `json:"gitDir"`
	Service string `json:"service"`
	Port    int    `json:"port"`
	// Ready is set by the first successful start. Until then the databases
	// count as new, and the seed still has to run.
	Ready bool `json:"ready"`
	// Empty is set until the databases first start. Only then is a dump
	// restored, so that it never replaces data that a branch already has.
	Empty bool `json:"empty"`
	// Data says what new databases start with, if anything: the name of a dump
	// file, or the branch it was copied from.
	Data string `json:"data,omitempty"`
}

func (s *state) project() string { return cmp.Or(s.Prefix, cliPrefix) + s.Name }

// NewManager reads BRANCHBOX_HOME and BRANCHBOX_PORT.
func NewManager(out, log io.Writer) (*Manager, error) {
	m := &Manager{port: defaultPort, proxy: proxyName, prefix: cliPrefix, out: out, log: log, home: os.Getenv("BRANCHBOX_HOME")}
	if m.home == "" {
		data := os.Getenv("XDG_DATA_HOME")
		if data == "" {
			h, err := os.UserHomeDir()
			if err != nil {
				return nil, err
			}
			data = filepath.Join(h, ".local", "share")
		}
		m.home = filepath.Join(data, "branchbox")
	}
	var err error
	if m.home, err = filepath.Abs(m.home); err != nil {
		return nil, err
	}
	if v := os.Getenv("BRANCHBOX_PORT"); v != "" {
		if m.port, err = strconv.Atoi(v); err != nil || m.port < 1 || m.port > 65535 {
			return nil, fmt.Errorf("BRANCHBOX_PORT must be a port number, not %q", v)
		}
	}
	return m, nil
}

// advice picks what to do next: a command, or something on the page.
func (m *Manager) advice(command, page string) string {
	if m.gateway != nil {
		return page
	}
	return command
}

func (m *Manager) logf(f string, a ...any)     { fmt.Fprintf(m.log, f+"\n", a...) }
func (m *Manager) dir(name string) string      { return filepath.Join(m.home, "envs", name) }
func (m *Manager) url(name string) string      { return fmt.Sprintf("http://%s.localhost:%d", name, m.port) }
func (m *Manager) composePath(s *state) string { return filepath.Join(m.dir(s.Name), "compose.json") }

// lock keeps two BranchBox processes from changing the same thing at once.
func (m *Manager) lock(ctx context.Context, name string) (func(), error) {
	dir := filepath.Join(m.home, "locks")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() { f.Close() }, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			f.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// load returns fs.ErrNotExist when there is no such environment.
func (m *Manager) load(name string) (*state, error) {
	raw, err := os.ReadFile(filepath.Join(m.dir(name), "state.json"))
	if err != nil {
		return nil, err
	}
	s := &state{}
	if err := json.Unmarshal(raw, s); err != nil {
		return nil, fmt.Errorf("%s: %w", m.dir(name), err)
	}
	return s, nil
}

func (m *Manager) save(s *state) error {
	raw, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	p := filepath.Join(m.dir(s.Name), "state.json")
	if err := os.WriteFile(p+".tmp", raw, 0o600); err != nil {
		return err
	}
	return os.Rename(p+".tmp", p)
}

func (m *Manager) states() ([]*state, error) {
	entries, err := os.ReadDir(filepath.Join(m.home, "envs"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	var out []*state
	for _, e := range entries {
		s, err := m.load(e.Name())
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, nil
}

type container struct {
	ID, Name, Project, Service, State, Status string
	Networks                                  []string
}

func (c container) failed() bool {
	return c.State == "restarting" || c.State == "dead" || (c.State == "exited" && !strings.HasPrefix(c.Status, "Exited (0)"))
}

// containers lists containers of one project, or of all with "".
func containers(ctx context.Context, project string) ([]container, error) {
	filter := "label=" + projectLabel
	if project != "" {
		filter += "=" + project
	}
	// oneoff containers are leftovers of docker compose run, not services.
	out, err := docker(ctx, "ps", "-a", "--no-trunc", "--filter", filter, "--format",
		`{{.ID}}|{{.Names}}|{{.Label "`+projectLabel+`"}}|{{.Label "`+serviceLabel+`"}}|{{.State}}|{{.Status}}|{{.Networks}}|{{.Label "com.docker.compose.oneoff"}}`)
	if err != nil {
		return nil, err
	}
	var cs []container
	for l := range strings.Lines(out) {
		f := strings.Split(strings.TrimSpace(l), "|")
		if len(f) != 8 || f[7] == "True" {
			continue
		}
		cs = append(cs, container{f[0], f[1], f[2], f[3], f[4], f[5], strings.Split(f[6], ",")})
	}
	return cs, nil
}

func webContainer(cs []container, s *state) *container {
	for i := range cs {
		if cs[i].Project == s.project() && cs[i].Service == s.Service {
			return &cs[i]
		}
	}
	return nil
}

// routes lists the environments whose web container is up.
func (m *Manager) routes(ctx context.Context) ([]route, error) {
	states, err := m.states()
	if err != nil {
		return nil, err
	}
	cs, err := containers(ctx, "")
	if err != nil {
		return nil, err
	}
	var out []route
	for _, s := range states {
		if c := webContainer(cs, s); c != nil && c.State == "running" {
			out = append(out, route{s.Name, c.Name, s.Port, c.Networks})
		}
	}
	return out, nil
}

// List prints every environment.
func (m *Manager) List(ctx context.Context) error {
	states, err := m.states()
	if err != nil {
		return err
	}
	if len(states) == 0 {
		fmt.Fprintln(m.out, "No environments. Create one with: branchbox up <branch>")
		return nil
	}
	cs, err := containers(ctx, "")
	if err != nil {
		return err
	}
	w := tabwriter.NewWriter(m.out, 0, 4, 3, ' ', 0)
	fmt.Fprintln(w, "BRANCH\tCOMMIT\tSTATUS\tURL")
	for _, s := range states {
		status, url := "stopped", "-"
		if c := webContainer(cs, s); c != nil && c.State == "running" {
			status, url = "running", m.url(s.Name)
		} else if c != nil && c.failed() {
			status = "failed"
		}
		fmt.Fprintf(w, "%s\t%.7s\t%s\t%s\n", s.Branch, s.Commit, status, url)
	}
	return w.Flush()
}

// find locks and loads an existing environment.
func (m *Manager) find(ctx context.Context, branch string) (*state, func(), error) {
	name := Slug(branch)
	unlock, err := m.lock(ctx, "env-"+name)
	if err != nil {
		return nil, nil, err
	}
	s, err := m.lookup(branch)
	if err != nil {
		unlock()
		return nil, nil, err
	}
	return s, unlock, nil
}

// lookup loads an existing environment without locking it.
func (m *Manager) lookup(branch string) (*state, error) {
	s, err := m.load(Slug(branch))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("no environment for %q; see: branchbox list", branch)
	}
	if err != nil {
		return nil, err
	}
	// The environment's own name works too, but not another branch's name
	// that happens to shorten to the same one.
	if branch != s.Branch && branch != s.Name {
		return nil, fmt.Errorf("no environment for %q; %q belongs to the branch %q", branch, s.Name, s.Branch)
	}
	return s, nil
}

// Down removes the containers and keeps the databases.
func (m *Manager) Down(ctx context.Context, branch string) error {
	s, unlock, err := m.find(ctx, branch)
	if err != nil {
		return err
	}
	defer unlock()
	if err := m.removeContainers(ctx, s); err != nil {
		return err
	}
	if err := m.syncProxy(ctx); err != nil {
		return err
	}
	fmt.Fprintf(m.out, "%s is down. Its databases are kept; branchbox delete %s removes them.\n", s.Branch, s.Branch)
	return nil
}

// Delete removes everything the environment created.
func (m *Manager) Delete(ctx context.Context, branch string) error {
	s, unlock, err := m.find(ctx, branch)
	if err != nil {
		return err
	}
	defer unlock()
	if err := m.wipe(ctx, s); err != nil {
		return err
	}
	images, err := lines(ctx, "images", "-q", "--no-trunc", "--filter", "label="+projectLabel+"="+s.project())
	if err != nil {
		return err
	}
	if len(images) > 0 {
		if _, err := docker(ctx, append([]string{"rmi", "-f"}, images...)...); err != nil {
			return err
		}
	}
	if err := os.RemoveAll(m.dir(s.Name)); err != nil {
		return err
	}
	if err := m.syncProxy(ctx); err != nil {
		return err
	}
	fmt.Fprintf(m.out, "%s is deleted, databases included.\n", s.Branch)
	return nil
}

func (m *Manager) removeContainers(ctx context.Context, s *state) error {
	label := "label=" + projectLabel + "=" + s.project()
	ids, err := lines(ctx, "ps", "-aq", "--filter", label)
	if err != nil {
		return err
	}
	if len(ids) > 0 {
		m.logf("Stopping %s", s.Branch)
		vols, err := lines(ctx, append([]string{"inspect", "-f", `{{range .Mounts}}{{if eq .Type "volume"}}{{println .Name}}{{end}}{{end}}`}, ids...)...)
		if err != nil {
			return err
		}
		if _, err := docker(ctx, append([]string{"stop"}, ids...)...); err != nil {
			return err
		}
		if _, err := docker(ctx, append([]string{"rm", "-f", "-v"}, ids...)...); err != nil {
			return err
		}
		// rm -v misses the anonymous volumes that Compose carried over when it
		// recreated a container. The databases are in named volumes.
		for _, v := range vols {
			if anonymousVolume.MatchString(v) {
				_, _ = docker(ctx, "volume", "rm", v) // most are gone already
			}
		}
	}
	nets, err := lines(ctx, "network", "ls", "-q", "--filter", label)
	if err != nil {
		return err
	}
	for _, n := range nets {
		_, _ = docker(ctx, "network", "disconnect", "-f", n, m.proxy) // it may not be connected
		if _, err := docker(ctx, "network", "rm", n); err != nil {
			return err
		}
	}
	return nil
}

// wipe removes containers, volumes and the checkout.
func (m *Manager) wipe(ctx context.Context, s *state) error {
	if err := m.removeContainers(ctx, s); err != nil {
		return err
	}
	vols, err := lines(ctx, "volume", "ls", "-q", "--filter", "label="+projectLabel+"="+s.project())
	if err != nil {
		return err
	}
	// Once data is deleted there is no way back, so cancelling comes too late,
	// and what is recorded must be true even if BranchBox is killed here.
	ctx = context.WithoutCancel(ctx)
	s.Ready, s.Empty = false, true
	if err := m.save(s); err != nil {
		return err
	}
	if len(vols) > 0 {
		if _, err := docker(ctx, append([]string{"volume", "rm"}, vols...)...); err != nil {
			return err
		}
	}
	if err := os.RemoveAll(m.homeDir(s)); err != nil { // only a server has one, and it is root
		return err
	}
	src := filepath.Join(m.dir(s.Name), "src")
	if err := os.RemoveAll(src); err != nil {
		// Containers can leave files here that belong to root.
		if _, derr := docker(ctx, "run", "--rm", "-v", m.dir(s.Name)+":/env", proxyImage, "rm", "-rf", "/env/src"); derr != nil {
			return errors.Join(err, derr)
		}
	}
	return nil
}
