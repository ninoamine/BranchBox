package box

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// ConfigFile is the name of the file that describes a project to BranchBox.
const ConfigFile = "branchbox.yml"

// Config is the content of branchbox.yml.
type Config struct {
	Web struct {
		Service string `yaml:"service"`
		Port    int    `yaml:"port"`
		Health  string `yaml:"health"`
	} `yaml:"web"`
	Databases []string      `yaml:"databases"`
	Migrate   *Command      `yaml:"migrate"`
	Seed      *Command      `yaml:"seed"`
	Compose   []string      `yaml:"compose"`
	Timeout   time.Duration `yaml:"timeout"`
}

// Command runs in a service. File, a path in the repository, is its input.
type Command struct {
	Service string `yaml:"service"`
	Command string `yaml:"command"`
	File    string `yaml:"file"`
}

const configExample = `web:
  service: app    # the Compose service that serves HTTP
  port: 3000      # the port it listens on inside the container
databases: [postgres]`

// LoadConfig reads branchbox.yml from the first of dirs that has one.
func LoadConfig(dirs ...string) (*Config, error) {
	for _, d := range dirs {
		raw, err := os.ReadFile(filepath.Join(d, ConfigFile))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		return parseConfig(raw)
	}
	return nil, fmt.Errorf("no %s in the branch or in the repository root; create one like this:\n\n%s", ConfigFile, configExample)
}

func parseConfig(raw []byte) (*Config, error) {
	c := &Config{Timeout: 2 * time.Minute}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(c); err != nil {
		return nil, fmt.Errorf("%s: %w", ConfigFile, err)
	}
	bad := func(f string, a ...any) (*Config, error) {
		return nil, fmt.Errorf("%s: %s", ConfigFile, fmt.Sprintf(f, a...))
	}
	if c.Web.Service == "" {
		return bad("web.service is required")
	}
	if c.Web.Port < 1 || c.Web.Port > 65535 {
		return bad("web.port must be between 1 and 65535")
	}
	if c.Web.Health != "" && !strings.HasPrefix(c.Web.Health, "/") {
		return bad("web.health must be a path that starts with /")
	}
	if slices.Contains(c.Databases, c.Web.Service) {
		return bad("%q cannot be both the web service and a database", c.Web.Service)
	}
	if c.Timeout <= 0 {
		return bad("timeout must be positive")
	}
	if c.Migrate != nil && c.Migrate.File != "" {
		return bad("migrate does not take a file")
	}
	for name, cmd := range map[string]*Command{"migrate": c.Migrate, "seed": c.Seed} {
		if cmd != nil && (cmd.Service == "" || cmd.Command == "") {
			return bad("%s needs a service and a command", name)
		}
	}
	if c.Seed != nil && c.Seed.File != "" && !filepath.IsLocal(c.Seed.File) {
		return bad("seed.file must be a path inside the repository")
	}
	return c, nil
}
