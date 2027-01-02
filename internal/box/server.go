package box

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// serverPrefix keeps the server's containers apart from those of the command
// line, which can run on the same machine.
const serverPrefix = "branchboxd-"

// mount is how the Docker host sees the folder that BranchBox keeps its data in:
// as a volume, or as a folder of its own.
type mount struct {
	volume string
	folder string
}

// Server is BranchBox running in a container, next to the branches it deploys.
type Server struct {
	*Manager
	Gateway *Gateway
	image   string // its own

	terminals sync.WaitGroup
}

// NewServer finds out how the container it runs in is set up. BRANCHBOX_HOME
// must be a volume or a mounted folder, and BRANCHBOX_PORT is the port that the
// Docker host publishes.
func NewServer(ctx context.Context, log io.Writer, ui http.Handler) (*Server, error) {
	m, err := NewManager(log, log)
	if err != nil {
		return nil, err
	}
	if _, err := docker(ctx, "version", "--format", "{{.Server.Version}}"); err != nil {
		return nil, fmt.Errorf("Docker is not available; is /var/run/docker.sock mounted? %w", err)
	}
	id, err := os.Hostname()
	if err != nil {
		return nil, err
	}
	raw, err := docker(ctx, "container", "inspect", "-f", "{{json .}}", id)
	if err != nil {
		return nil, fmt.Errorf("branchbox serve must run in a container of the same Docker, without a hostname of its own: %w", err)
	}
	var self struct {
		ID, Image string
		Mounts    []struct{ Type, Name, Source, Destination string }
	}
	if err := json.Unmarshal([]byte(raw), &self); err != nil {
		return nil, err
	}
	for _, v := range self.Mounts {
		switch {
		case v.Destination != m.home:
		case v.Type == "volume":
			m.data = &mount{volume: v.Name}
		case v.Type == "bind":
			m.data = &mount{folder: v.Source}
		}
	}
	if m.data == nil {
		return nil, fmt.Errorf("mount a volume at %s, or everything is lost with the container", m.home)
	}
	m.proxy, m.prefix = self.ID, serverPrefix
	m.gateway = newGateway(ui, m.port)
	return &Server{Manager: m, Gateway: m.gateway, image: self.Image}, nil
}

// Home is the folder that BranchBox keeps its data in.
func (s *Server) Home() string { return s.home }

// Connect makes the environments that are already running reachable again, after
// this container was replaced by a new one.
func (s *Server) Connect(ctx context.Context) error { return s.syncProxy(ctx) }

// Check is the outcome of one thing BranchBox depends on.
type Check struct {
	Name, Detail string
	OK           bool
}

// Checks tries what deploying a branch will need.
func (s *Server) Checks(ctx context.Context) []Check {
	version, err := docker(ctx, "version", "--format", "{{.Server.Version}}")
	control := Check{Name: "Control Docker", Detail: "Docker " + version, OK: err == nil}
	if err != nil {
		control.Detail = err.Error()
	}
	files := Check{Name: "Share repository files with branches", Detail: "A test container could read a file from BranchBox", OK: true}
	if err := s.checkFiles(ctx); err != nil {
		files.OK, files.Detail = false, err.Error()
	}
	return []Check{control, files}
}

// checkFiles mounts a file into a container the way a branch's files will be.
func (s *Server) checkFiles(ctx context.Context) error {
	dir, err := os.MkdirTemp(s.home, "check-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	want := rand.Text()
	if err := os.WriteFile(filepath.Join(dir, "file"), []byte(want), 0o600); err != nil {
		return err
	}
	rel := filepath.Base(dir) + "/file"
	arg := "type=volume,src=" + s.data.volume + ",dst=/check,readonly,volume-nocopy,volume-subpath=" + rel
	if s.data.volume == "" {
		arg = "type=bind,src=" + path.Join(s.data.folder, rel) + ",dst=/check,readonly"
	}
	got, err := docker(ctx, "run", "--rm", "--network", "none", "--mount", arg, "--entrypoint", "cat", s.image, "/check")
	if err != nil {
		return err
	}
	if got != want {
		return errors.New("a test container did not see the file that BranchBox wrote")
	}
	return nil
}

// checkoutVolume is the name, in a Compose project, of the volume that holds
// BranchBox's data.
const checkoutVolume = "branchbox-checkout"

// useHostPaths rewrites what a Compose project mounts from dirs, which are the
// checkout and other folders of the environment. Docker resolves such a path on
// its host, where they are inside a volume; left alone, the app would get an
// empty folder and no error.
func (m *Manager) useHostPaths(f *composeFile, dirs ...string) error {
	// translate returns the mount for a path in dirs, or nil for one that is
	// elsewhere on the Docker host.
	translate := func(source, target string, readOnly, create bool) (object, error) {
		var dir, rel string
		for _, d := range dirs {
			if r, err := filepath.Rel(d, source); err == nil && filepath.IsLocal(r) {
				dir, rel = d, r
			}
		}
		if dir == "" {
			return nil, nil
		}
		base, err := filepath.Rel(m.home, dir)
		if err != nil {
			return nil, err
		}
		root, err := os.OpenRoot(dir)
		if err != nil {
			return nil, err
		}
		defer root.Close()
		// The root refuses links that lead out of it.
		_, err = root.Stat(rel)
		if create && errors.Is(err, fs.ErrNotExist) {
			err = root.MkdirAll(rel, 0o755) // Docker does this too
		}
		if err != nil {
			return nil, fmt.Errorf("mount %s of the repository: %w", rel, err)
		}
		out := object{"target": target, "read_only": readOnly}
		sub := filepath.ToSlash(filepath.Join(base, rel))
		if m.data.volume == "" {
			out["type"], out["source"] = "bind", path.Join(m.data.folder, sub)
			return out, nil
		}
		out["type"], out["source"] = "volume", checkoutVolume
		out["volume"] = object{"subpath": sub, "nocopy": true}
		if f.section("volumes") == nil {
			f.doc["volumes"] = object{}
		}
		f.section("volumes")[checkoutVolume] = object{"name": m.data.volume, "external": true}
		return out, nil
	}

	for _, name := range slices.Sorted(maps.Keys(f.section("services"))) {
		s := f.service(name)
		list, _ := s["volumes"].([]any)
		for i, v := range list {
			b, _ := v.(object)
			if b["type"] != "bind" {
				continue
			}
			source, _ := b["source"].(string)
			target, _ := b["target"].(string)
			t, err := translate(source, target, b["read_only"] == true, true)
			if err != nil {
				return fmt.Errorf("the service %q: %w", name, err)
			}
			if t == nil {
				m.logf("warning: %s uses %s of the Docker host, which all branches share", name, source)
				continue
			}
			list[i] = t
		}
		// Compose mounts the files behind secrets and configs the same way.
		for kind, dir := range map[string]string{"secrets": "/run/secrets", "configs": "/"} {
			uses, _ := s[kind].([]any)
			var keep []any
			for _, u := range uses {
				use, _ := u.(object)
				source, _ := use["source"].(string)
				def, _ := f.section(kind)[source].(object)
				file, _ := def["file"].(string)
				if file == "" {
					keep = append(keep, u)
					continue
				}
				target, _ := use["target"].(string)
				if target == "" {
					target = source
				}
				if !strings.HasPrefix(target, "/") {
					target = path.Join(dir, target)
				}
				t, err := translate(file, target, true, false)
				if err != nil {
					return fmt.Errorf("the service %q: %w", name, err)
				}
				if t == nil {
					keep = append(keep, u)
					continue
				}
				list = append(list, t)
			}
			if len(keep) != len(uses) {
				s[kind] = keep
			}
			if len(keep) == 0 {
				delete(s, kind)
			}
		}
		if len(list) > 0 {
			s["volumes"] = list
		}
	}
	return nil
}

// Deployment says what to deploy.
type Deployment struct {
	Repo   string // the repository's name, which starts the environment's name
	GitDir string // a bare copy of the repository
	Branch string
	Env    string // the text of the .env file
	From   string // the environment whose PostgreSQL is copied into new databases
	Data   string // or a PostgreSQL dump file for them
	Fresh  bool   // replace the databases
}

// with returns a Manager that writes to w.
func (s *Server) with(w io.Writer) *Manager {
	m := *s.Manager
	m.out, m.log = w, w
	return &m
}

// Deploy builds and starts the latest commit of a branch. Like Stop and Delete,
// it reports its progress to w.
func (s *Server) Deploy(ctx context.Context, d Deployment, w io.Writer) error {
	r := &repo{name: d.Repo, root: d.GitDir, gitDir: d.GitDir, bare: true, env: d.Env}
	return s.with(w).up(ctx, r, d.Branch, UpOptions{From: d.From, Data: d.Data, Fresh: d.Fresh})
}

// Stop removes the containers and keeps the databases.
func (s *Server) Stop(ctx context.Context, name string, w io.Writer) error {
	m := s.with(w)
	m.out = io.Discard // it speaks of commands
	return m.Down(ctx, name)
}

// Delete removes the environment and its databases.
func (s *Server) Delete(ctx context.Context, name string, w io.Writer) error {
	return s.with(w).Delete(ctx, name)
}

// Dump writes the PostgreSQL database of a running environment to w, in the
// format that Deploy takes as Data.
func (s *Server) Dump(ctx context.Context, name string, w io.Writer) error {
	x, err := s.lookup(name)
	if err != nil {
		return err
	}
	db, err := s.postgres(ctx, x, &repo{root: x.GitDir, gitDir: x.GitDir, bare: true}, x.Branch)
	if err != nil {
		return err
	}
	return dump(ctx, db, x.Branch, w)
}

// Tail returns the last lines that the services of an environment printed.
func (s *Server) Tail(ctx context.Context, name, service string, n int) (string, error) {
	var b strings.Builder
	err := s.with(&b).Logs(ctx, name, LogsOptions{Service: service, Tail: strconv.Itoa(n)})
	return b.String(), err
}

// Environment is a branch that was deployed.
type Environment struct {
	Name, Branch, Commit, URL string
	GitDir                    string
	Status                    string   // running, stopped or failed
	Data                      string   // what its databases started with, if not empty
	Services                  []string // those with a container
}

// Environments lists what was deployed from one repository, or from all with "".
func (s *Server) Environments(ctx context.Context, gitDir string) ([]Environment, error) {
	states, err := s.states()
	if err != nil {
		return nil, err
	}
	states = slices.DeleteFunc(states, func(x *state) bool { return gitDir != "" && x.GitDir != gitDir })
	if len(states) == 0 {
		return nil, nil
	}
	cs, err := containers(ctx, "")
	if err != nil {
		return nil, err
	}
	var out []Environment
	for _, x := range states {
		e := Environment{Name: x.Name, Branch: x.Branch, Commit: x.Commit, GitDir: x.GitDir, Data: x.Data, URL: s.url(x.Name), Status: "stopped"}
		if c := webContainer(cs, x); c != nil && c.State == "running" {
			e.Status = "running"
		} else if c != nil && c.failed() {
			e.Status = "failed"
		}
		for _, c := range cs {
			if c.Project == x.project() {
				e.Services = append(e.Services, c.Service)
			}
		}
		slices.Sort(e.Services)
		e.Services = slices.Compact(e.Services)
		out = append(out, e)
	}
	return out, nil
}
