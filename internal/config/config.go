// Package config loads and validates the prober's YAML configuration file.
package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"sigs.k8s.io/yaml"
)

const (
	defaultInterval      = 30 * time.Second
	defaultTimeout       = 20 * time.Second
	defaultListenAddress = ":8080"
	sourceExisting       = "existing"
	sourceManaged        = "managed"
)

var nameRE = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

// Config is the validated prober configuration.
type Config struct {
	Instance      string // names this prober installation; empty when unset
	Interval      time.Duration
	Timeout       time.Duration
	ListenAddress string
	Backends      []Backend
}

// Backend is one driver process and the targets it is asked to check.
type Backend struct {
	Name    string
	Driver  Driver
	Targets []Target
}

// Driver locates a backend's driver process.
type Driver struct{ Address string }

// Target is one thing a backend checks.
type Target struct {
	Name          string
	Ref           string // the target as the backend's driver knows it; defaults to Name
	Kind          string
	Source        string
	ClientKind    string
	ClientVersion string
	Params        map[string]string
}

type file struct {
	Instance      string        `json:"instance"`
	Interval      string        `json:"interval"`
	Timeout       string        `json:"timeout"`
	ListenAddress string        `json:"listenAddress"`
	Backends      []fileBackend `json:"backends"`
}

type fileBackend struct {
	Name    string       `json:"name"`
	Driver  fileDriver   `json:"driver"`
	Targets []fileTarget `json:"targets"`
}

type fileDriver struct {
	Address string `json:"address"`
}

type fileTarget struct {
	Name          string            `json:"name"`
	Ref           string            `json:"ref"`
	Kind          string            `json:"kind"`
	Source        string            `json:"source"`
	ClientKind    string            `json:"clientKind"`
	ClientVersion string            `json:"clientVersion"`
	Params        map[string]string `json:"params"`
}

// Load reads and parses the configuration file at path.
func Load(path string) (Config, error) {
	data, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return Config{}, fmt.Errorf("reading config: %w", err)
	}
	return Parse(data)
}

// Parse decodes YAML data, applies defaults and validates the result.
// Every validation problem is reported together.
func Parse(data []byte) (Config, error) {
	var f file
	if err := yaml.UnmarshalStrict(data, &f); err != nil {
		return Config{}, fmt.Errorf("parsing config: %w", err)
	}

	cfg := Config{
		Interval:      defaultInterval,
		Timeout:       defaultTimeout,
		ListenAddress: defaultListenAddress,
	}
	var errs []error

	if f.Interval != "" {
		d, err := time.ParseDuration(f.Interval)
		if err != nil {
			errs = append(errs, fmt.Errorf("interval %q: %w", f.Interval, err))
		} else {
			cfg.Interval = d
		}
	}
	if f.Timeout != "" {
		d, err := time.ParseDuration(f.Timeout)
		if err != nil {
			errs = append(errs, fmt.Errorf("timeout %q: %w", f.Timeout, err))
		} else {
			cfg.Timeout = d
		}
	}
	if f.ListenAddress != "" {
		cfg.ListenAddress = f.ListenAddress
	}
	if f.Instance != "" {
		if !nameRE.MatchString(f.Instance) {
			errs = append(errs, fmt.Errorf("instance %q must match %s", f.Instance, nameRE))
		}
		cfg.Instance = f.Instance
	}

	if cfg.Interval <= 0 {
		errs = append(errs, fmt.Errorf("interval %s must be greater than 0", cfg.Interval))
	}
	if cfg.Timeout <= 0 {
		errs = append(errs, fmt.Errorf("timeout %s must be greater than 0", cfg.Timeout))
	} else if cfg.Interval > 0 && cfg.Timeout >= cfg.Interval {
		errs = append(errs, fmt.Errorf("timeout %s must be shorter than interval %s", cfg.Timeout, cfg.Interval))
	}

	if len(f.Backends) == 0 {
		errs = append(errs, errors.New("at least one backend is required"))
	}

	seenBackends := map[string]bool{}
	for _, fb := range f.Backends {
		b := Backend{Name: fb.Name, Driver: Driver{Address: fb.Driver.Address}}
		if !nameRE.MatchString(fb.Name) {
			errs = append(errs, fmt.Errorf("backend name %q must match %s", fb.Name, nameRE))
		}
		if seenBackends[fb.Name] {
			errs = append(errs, fmt.Errorf("duplicate backend name %q", fb.Name))
		}
		seenBackends[fb.Name] = true
		if fb.Driver.Address == "" {
			errs = append(errs, fmt.Errorf("backend %q: driver address must not be empty", fb.Name))
		}

		seenTargets := map[string]bool{}
		for _, ft := range fb.Targets {
			t := Target(ft)
			if t.Ref == "" {
				t.Ref = t.Name
			}
			if t.Source == "" {
				t.Source = sourceExisting
			}
			if !nameRE.MatchString(ft.Name) {
				errs = append(errs, fmt.Errorf("backend %q: target name %q must match %s", fb.Name, ft.Name, nameRE))
			}
			if seenTargets[ft.Name] {
				errs = append(errs, fmt.Errorf("backend %q: duplicate target name %q", fb.Name, ft.Name))
			}
			seenTargets[ft.Name] = true
			if t.Kind != "kube" && t.Kind != "node" {
				errs = append(errs, fmt.Errorf("backend %q target %q: kind %q must be \"kube\" or \"node\"", fb.Name, ft.Name, t.Kind))
			}
			switch t.Source {
			case sourceExisting:
			case sourceManaged:
				if t.ClientKind == "" || t.ClientVersion == "" {
					errs = append(errs, fmt.Errorf("backend %q target %q: source %q needs clientKind and clientVersion", fb.Name, ft.Name, t.Source))
				}
			default:
				errs = append(errs, fmt.Errorf("backend %q target %q: source %q is not supported, only %q or %q", fb.Name, ft.Name, t.Source, sourceExisting, sourceManaged))
			}
			b.Targets = append(b.Targets, t)
		}
		cfg.Backends = append(cfg.Backends, b)
	}

	if err := errors.Join(errs...); err != nil {
		return Config{}, err
	}
	return cfg, nil
}
