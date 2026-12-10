// Package teleport is the Teleport driver: it runs tbot, Teleport's
// machine-identity agent, as a child process and answers kube checks through
// the kubeconfigs tbot writes.
package teleport

import (
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/giantswarm/access-prober/drivers/kubeproxy"
)

// Config is what the driver needs to run tbot against one Teleport proxy.
type Config struct {
	ProxyServer     string        // host:port
	JoinMethod      string        // "bound_keypair" or "kubernetes"
	JoinToken       string        // name of the join token
	StateDir        string        // absolute
	DiagAddr        string        // host:port of tbot's diagnostics listener
	CredentialTTL   time.Duration // must be > 0; the caller applies the default (20m)
	RenewalInterval time.Duration // must be > 0 and < CredentialTTL; the caller applies the default (5m)
	Targets         []string      // Teleport Kubernetes cluster names
}

// joinMethods are the join methods the driver accepts. Neither puts a secret
// into the join token: with them it is only the token's name.
var joinMethods = []string{"bound_keypair", "kubernetes"}

// Validate reports every problem with c together.
func (c Config) Validate() error {
	var errs []error
	if c.ProxyServer == "" {
		errs = append(errs, errors.New("proxy server must not be empty"))
	} else if host, port, err := net.SplitHostPort(c.ProxyServer); err != nil || host == "" || port == "" {
		errs = append(errs, fmt.Errorf("proxy server %q must be host:port", c.ProxyServer))
	}
	if !slices.Contains(joinMethods, c.JoinMethod) {
		errs = append(errs, fmt.Errorf("join method %q is not supported; it must be %q or %q", c.JoinMethod, joinMethods[0], joinMethods[1]))
	}
	if c.JoinToken == "" {
		errs = append(errs, errors.New("join token must not be empty"))
	}
	if c.DiagAddr == "" {
		errs = append(errs, errors.New("diag address must not be empty"))
	}
	if !filepath.IsAbs(c.StateDir) {
		errs = append(errs, fmt.Errorf("state dir %q must be an absolute path", c.StateDir))
	}
	if len(c.Targets) == 0 {
		errs = append(errs, errors.New("at least one target is required"))
	}
	seen := map[string]bool{}
	for _, t := range c.Targets {
		if err := kubeproxy.ValidateRef(t); err != nil {
			errs = append(errs, fmt.Errorf("target %q: %w", t, err))
		}
		if seen[t] {
			errs = append(errs, fmt.Errorf("duplicate target %q", t))
		}
		seen[t] = true
	}
	if c.CredentialTTL <= 0 {
		errs = append(errs, fmt.Errorf("credential TTL %s must be greater than 0", c.CredentialTTL))
	}
	if c.RenewalInterval <= 0 {
		errs = append(errs, fmt.Errorf("renewal interval %s must be greater than 0", c.RenewalInterval))
	}
	if c.CredentialTTL > 0 && c.RenewalInterval > 0 && c.RenewalInterval >= c.CredentialTTL {
		errs = append(errs, fmt.Errorf("renewal interval %s must be shorter than credential TTL %s", c.RenewalInterval, c.CredentialTTL))
	}
	return errors.Join(errs...)
}

// OutputName is the name of the tbot output for target i.
func OutputName(i int) string { return "kube-" + strconv.Itoa(i) }

// OutputDir is the directory tbot writes the output for target i to.
func (c Config) OutputDir(i int) string {
	return filepath.Join(c.kubeDir(), strconv.Itoa(i))
}

// kubeDir holds every target's output directory.
func (c Config) kubeDir() string { return filepath.Join(c.StateDir, "kube") }

// KubeconfigPath is the kubeconfig tbot writes for target i.
func (c Config) KubeconfigPath(i int) string {
	return filepath.Join(c.OutputDir(i), "kubeconfig.yaml")
}

// StorageDir is tbot's internal storage directory.
func (c Config) StorageDir() string { return filepath.Join(c.StateDir, "storage") }

// TbotConfigPath is where the rendered tbot configuration is written.
func (c Config) TbotConfigPath() string { return filepath.Join(c.StateDir, "tbot.yaml") }

type tbotConfig struct {
	Version         string        `json:"version"`
	ProxyServer     string        `json:"proxy_server"`
	Onboarding      tbotOnboard   `json:"onboarding"`
	Storage         tbotDirectory `json:"storage"`
	DiagAddr        string        `json:"diag_addr"`
	CredentialTTL   string        `json:"credential_ttl"`
	RenewalInterval string        `json:"renewal_interval"`
	Outputs         []tbotOutput  `json:"outputs"`
}

type tbotOnboard struct {
	JoinMethod string `json:"join_method"`
	Token      string `json:"token"`
}

type tbotDirectory struct {
	Type string `json:"type"`
	Path string `json:"path"`
}

type tbotOutput struct {
	Type        string         `json:"type"`
	Name        string         `json:"name"`
	Destination tbotDirectory  `json:"destination"`
	Selectors   []tbotSelector `json:"selectors"`
}

type tbotSelector struct {
	Name string `json:"name"`
}

// RenderTbotConfig renders the tbot configuration file for c: one
// kubernetes/v2 output per target, in Targets order.
func RenderTbotConfig(c Config) ([]byte, error) {
	if err := c.Validate(); err != nil {
		return nil, fmt.Errorf("invalid teleport config: %w", err)
	}
	cfg := tbotConfig{
		Version:         "v2",
		ProxyServer:     c.ProxyServer,
		Onboarding:      tbotOnboard{JoinMethod: c.JoinMethod, Token: c.JoinToken},
		Storage:         tbotDirectory{Type: "directory", Path: c.StorageDir()},
		DiagAddr:        c.DiagAddr,
		CredentialTTL:   c.CredentialTTL.String(),
		RenewalInterval: c.RenewalInterval.String(),
	}
	for i, target := range c.Targets {
		cfg.Outputs = append(cfg.Outputs, tbotOutput{
			Type:        "kubernetes/v2",
			Name:        OutputName(i),
			Destination: tbotDirectory{Type: "directory", Path: c.OutputDir(i)},
			Selectors:   []tbotSelector{{Name: target}},
		})
	}
	out, err := yaml.Marshal(cfg)
	if err != nil {
		return nil, fmt.Errorf("rendering tbot config: %w", err)
	}
	return out, nil
}
