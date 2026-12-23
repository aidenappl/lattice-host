// Package env holds the agent's configuration: host.yaml under ProgramData,
// plus the version stamped in at build time.
package env

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"time"

	"gopkg.in/yaml.v3"
)

// Version is set with -ldflags "-X github.com/aidenappl/lattice-host/env.Version=v1.2.3".
var Version = "dev"

// Dir is where the agent keeps its config, token and state.
// C:\ProgramData\Lattice on Windows; LATTICE_HOST_DIR overrides it (tests, dev).
func Dir() string {
	if d := os.Getenv("LATTICE_HOST_DIR"); d != "" {
		return d
	}
	if runtime.GOOS == "windows" {
		base := os.Getenv("ProgramData")
		if base == "" {
			base = `C:\ProgramData`
		}
		return filepath.Join(base, "Lattice")
	}
	return "/var/lib/lattice-host"
}

// ConfigPath is host.yaml.
func ConfigPath() string { return filepath.Join(Dir(), "host.yaml") }

// Intervals are collection schedules, in Go duration syntax in host.yaml.
type Intervals struct {
	Metrics   Duration `yaml:"metrics"`
	Capacity  Duration `yaml:"capacity"`
	Health    Duration `yaml:"health"`
	Inventory Duration `yaml:"inventory"`
	Updates   Duration `yaml:"updates"`
}

// Config is host.yaml.
type Config struct {
	APIURL string `yaml:"api_url"`
	// WritableModules allows write commands per module (hyperv,
	// windows.updates, windows.licence, windows.reboot, agent.update, images.build). Empty by default:
	// the agent is read-only until an operator on the host opts in.
	WritableModules []string  `yaml:"writable_modules"`
	Intervals       Intervals `yaml:"intervals"`
	// BuildDir is where image_build caches the cloud image and builds
	// (needs ~10 GB free; the service account needs modify). Default: next
	// to the host's VirtualHardDiskPath, else <agent dir>\build.
	BuildDir string `yaml:"build_dir,omitempty"`
	// ServerID is written by join.
	ServerID int64 `yaml:"server_id,omitempty"`
}

// Defaults per APL-922.
func Defaults() Config {
	return Config{
		WritableModules: []string{},
		Intervals: Intervals{
			Metrics:   Duration(15 * time.Second),
			Capacity:  Duration(60 * time.Second),
			Health:    Duration(15 * time.Minute),
			Inventory: Duration(time.Hour),
			Updates:   Duration(6 * time.Hour),
		},
	}
}

// Load reads host.yaml, filling unset fields with defaults. A missing file
// returns the defaults and fs.ErrNotExist.
func Load(path string) (Config, error) {
	c := Defaults()
	b, err := os.ReadFile(path)
	if err != nil {
		return c, err
	}
	if err := yaml.Unmarshal(b, &c); err != nil {
		return c, fmt.Errorf("%s: %w", path, err)
	}
	d := Defaults()
	for _, p := range []struct{ v, def *Duration }{
		{&c.Intervals.Metrics, &d.Intervals.Metrics}, {&c.Intervals.Capacity, &d.Intervals.Capacity},
		{&c.Intervals.Health, &d.Intervals.Health}, {&c.Intervals.Inventory, &d.Intervals.Inventory},
		{&c.Intervals.Updates, &d.Intervals.Updates},
	} {
		if *p.v <= 0 {
			*p.v = *p.def
		}
	}
	if c.WritableModules == nil {
		c.WritableModules = []string{}
	}
	return c, c.Validate()
}

// Validate refuses unknown writable modules and intervals short enough to
// blow the agent's CPU budget.
func (c Config) Validate() error {
	var errs []error
	for _, m := range c.WritableModules {
		if !slices.Contains(KnownModules, m) {
			errs = append(errs, fmt.Errorf("writable_modules: unknown module %q", m))
		}
	}
	if time.Duration(c.Intervals.Metrics) < 5*time.Second {
		errs = append(errs, errors.New("intervals.metrics must be at least 5s"))
	}
	if time.Duration(c.Intervals.Capacity) < 15*time.Second {
		errs = append(errs, errors.New("intervals.capacity must be at least 15s"))
	}
	return errors.Join(errs...)
}

// KnownModules are the modules writable_modules may name.
var KnownModules = []string{"hyperv", "windows.updates", "windows.licence", "windows.reboot", "agent.update", "images.build"}

// Writable reports whether a module is allowed to change the host.
func (c Config) Writable(module string) bool { return slices.Contains(c.WritableModules, module) }

// Save writes host.yaml (join does this).
func Save(path string, c Config) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	b, err := yaml.Marshal(c)
	if err != nil {
		return err
	}
	return os.WriteFile(path, b, 0o640)
}

// Duration is a time.Duration that reads "15s" from YAML.
type Duration time.Duration

func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	v, err := time.ParseDuration(n.Value)
	if err != nil {
		return err
	}
	*d = Duration(v)
	return nil
}

func (d Duration) MarshalYAML() (any, error) { return time.Duration(d).String(), nil }

// D returns the time.Duration.
func (d Duration) D() time.Duration { return time.Duration(d) }
