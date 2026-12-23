package box

import (
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
)

type object = map[string]any

// composeFile is a resolved Compose project (docker compose config --format json).
type composeFile struct {
	project string
	doc     object
}

func parseCompose(project string, raw []byte) (*composeFile, error) {
	f := &composeFile{project: project}
	if err := json.Unmarshal(raw, &f.doc); err != nil {
		return nil, fmt.Errorf("read the resolved Compose project: %w", err)
	}
	return f, nil
}

func (f *composeFile) section(name string) object {
	s, _ := f.doc[name].(object)
	return s
}

func (f *composeFile) service(name string) object {
	s, _ := f.section("services")[name].(object)
	return s
}

// isolate rewrites the project so that several copies can run side by side and
// share no data. src is the branch's checkout.
func (f *composeFile) isolate(cfg *Config, src string) error {
	names := append([]string{cfg.Web.Service}, cfg.Databases...)
	for _, c := range []*Command{cfg.Migrate, cfg.Seed} {
		if c != nil {
			names = append(names, c.Service)
		}
	}
	for _, n := range names {
		if f.service(n) == nil {
			return fmt.Errorf("%s names the service %q, but the Compose file has only: %s", ConfigFile, n,
				strings.Join(slices.Sorted(maps.Keys(f.section("services"))), ", "))
		}
	}
	if mode, _ := f.service(cfg.Web.Service)["network_mode"].(string); mode != "" {
		return fmt.Errorf("the web service %q uses network_mode %q, which BranchBox cannot route to", cfg.Web.Service, mode)
	}

	f.doc["name"] = f.project
	// Fixed names would make two branches use the same volume or network.
	for _, sec := range []string{"volumes", "networks"} {
		for key, v := range f.section(sec) {
			if o, ok := v.(object); ok && o["external"] != true {
				o["name"] = f.project + "_" + key
			}
		}
	}
	// A tag set in the Compose file is shared by all branches: give each
	// branch its own, also in services that reuse an image built by another.
	built := map[string]string{}
	for name := range f.section("services") {
		if s := f.service(name); s["build"] != nil {
			own := f.project + "-" + name
			if tag, _ := s["image"].(string); tag != "" {
				built[tag] = own
			}
			s["image"] = own
		}
	}
	for name := range f.section("services") {
		s := f.service(name)
		if tag, _ := s["image"].(string); s["build"] == nil && built[tag] != "" {
			s["image"] = built[tag]
		}
		delete(s, "ports") // the proxy is the only way in
		delete(s, "container_name")
	}
	for _, db := range cfg.Databases {
		if err := f.checkPrivate(db, src); err != nil {
			return err
		}
	}
	return nil
}

func (f *composeFile) mounts(service string) []object {
	var out []object
	list, _ := f.service(service)["volumes"].([]any)
	for _, v := range list {
		if m, ok := v.(object); ok {
			out = append(out, m)
		}
	}
	return out
}

// checkPrivate refuses database storage that other branches, or the user's
// normal environment, would write to as well.
func (f *composeFile) checkPrivate(service, src string) error {
	for _, m := range f.mounts(service) {
		if m["read_only"] == true {
			continue
		}
		source, _ := m["source"].(string)
		shared := ""
		switch m["type"] {
		case "bind":
			if rel, err := filepath.Rel(src, source); err != nil || !filepath.IsLocal(rel) {
				shared = "the folder " + source
			}
		case "volume":
			v, _ := f.section("volumes")[source].(object)
			opts, _ := v["driver_opts"].(object)
			if v["external"] == true || opts["device"] != nil {
				shared = "the volume " + source
			}
		}
		if shared != "" {
			return fmt.Errorf("the database %q stores data in %s, which every branch would share; use a normal named volume", service, shared)
		}
	}
	return nil
}

// persist gives a named volume to each path that the image keeps data in but
// the Compose file does not mount. Docker would use an anonymous volume there,
// and the data would be lost with the container. It reports whether the
// service has any volume to keep data in.
func (f *composeFile) persist(service string, paths []string) bool {
	mounted := map[string]bool{}
	for _, m := range f.mounts(service) {
		t, _ := m["target"].(string)
		mounted[filepath.Clean(t)] = true
	}
	s := f.service(service)
	list, _ := s["volumes"].([]any)
	for _, p := range paths {
		if mounted[filepath.Clean(p)] {
			continue
		}
		key := "branchbox-" + service + "-" + Slug(p)
		if f.section("volumes") == nil {
			f.doc["volumes"] = object{}
		}
		f.section("volumes")[key] = object{"name": f.project + "_" + key}
		list = append(list, object{"type": "volume", "source": key, "target": p})
	}
	if len(list) > 0 {
		s["volumes"] = list
	}
	return len(list) > 0
}

// knownData is where images that declare no volume keep their data.
func knownData(image string) []string {
	name, _, _ := strings.Cut(image[strings.LastIndex(image, "/")+1:], "@")
	name, _, _ = strings.Cut(name, ":")
	if name == "valkey" || name == "redis" {
		return []string{"/data"}
	}
	return nil
}
