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
	"strings"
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
	return &Server{m, m.gateway, self.Image}, nil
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

// useHostPaths rewrites what a Compose project mounts from the checkout. Docker
// resolves such a path on its host, where the checkout is inside a volume; left
// alone, the app would get an empty folder and no error.
func (m *Manager) useHostPaths(f *composeFile, src string) error {
	root, err := os.OpenRoot(src)
	if err != nil {
		return err
	}
	defer root.Close()
	base, err := filepath.Rel(m.home, src)
	if err != nil {
		return err
	}
	// translate returns the mount for a path in the checkout, or nil for one
	// that is elsewhere on the Docker host.
	translate := func(source, target string, readOnly, create bool) (object, error) {
		rel, err := filepath.Rel(src, source)
		if err != nil || !filepath.IsLocal(rel) {
			return nil, nil
		}
		// The root refuses links that lead out of the checkout.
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
