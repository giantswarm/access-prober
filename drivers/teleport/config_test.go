package teleport_test

import (
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/giantswarm/access-prober/drivers/teleport"
)

func validConfig() teleport.Config {
	return teleport.Config{
		ProxyServer:     "test.teleport.giantswarm.io:443",
		JoinMethod:      "bound_keypair",
		JoinToken:       "access-prober-dev",
		StateDir:        "/state",
		DiagAddr:        "127.0.0.1:9092",
		CredentialTTL:   20 * time.Minute,
		RenewalInterval: 5 * time.Minute,
		Targets:         []string{"test.teleport.giantswarm.io", "other"},
	}
}

func TestRenderTbotConfig(t *testing.T) {
	got, err := teleport.RenderTbotConfig(validConfig())
	if err != nil {
		t.Fatalf("RenderTbotConfig: %v", err)
	}
	const want = `
version: v2
proxy_server: test.teleport.giantswarm.io:443
onboarding:
  join_method: bound_keypair
  token: access-prober-dev
storage:
  type: directory
  path: /state/storage
diag_addr: 127.0.0.1:9092
credential_ttl: 20m0s
renewal_interval: 5m0s
outputs:
  - type: kubernetes/v2
    name: kube-0
    destination: {type: directory, path: /state/kube/0}
    selectors: [{name: test.teleport.giantswarm.io}]
  - type: kubernetes/v2
    name: kube-1
    destination: {type: directory, path: /state/kube/1}
    selectors: [{name: other}]
`
	var gotDoc, wantDoc any
	if err := yaml.Unmarshal(got, &gotDoc); err != nil {
		t.Fatalf("parsing rendered config: %v", err)
	}
	if err := yaml.Unmarshal([]byte(want), &wantDoc); err != nil {
		t.Fatalf("parsing want: %v", err)
	}
	gotJSON, _ := yaml.Marshal(gotDoc)
	wantJSON, _ := yaml.Marshal(wantDoc)
	if string(gotJSON) != string(wantJSON) {
		t.Errorf("rendered config differs\n got:\n%s\nwant:\n%s", gotJSON, wantJSON)
	}
}

func TestRenderTbotConfigRejectsInvalid(t *testing.T) {
	c := validConfig()
	c.Targets = nil
	if _, err := teleport.RenderTbotConfig(c); err == nil {
		t.Fatal("RenderTbotConfig accepted an invalid config")
	}
}

func TestPaths(t *testing.T) {
	c := validConfig()
	checks := map[string][2]string{
		"OutputName":     {teleport.OutputName(3), "kube-3"},
		"OutputDir":      {c.OutputDir(1), "/state/kube/1"},
		"KubeconfigPath": {c.KubeconfigPath(1), "/state/kube/1/kubeconfig.yaml"},
		"StorageDir":     {c.StorageDir(), "/state/storage"},
		"TbotConfigPath": {c.TbotConfigPath(), "/state/tbot.yaml"},
	}
	for name, v := range checks {
		if v[0] != v[1] {
			t.Errorf("%s = %q, want %q", name, v[0], v[1])
		}
	}
}

func TestValidateAcceptsValid(t *testing.T) {
	if err := validConfig().Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	for _, method := range []string{"bound_keypair", "kubernetes"} {
		c := validConfig()
		c.JoinMethod = method
		if err := c.Validate(); err != nil {
			t.Errorf("Validate with join method %q: %v", method, err)
		}
	}
}

func TestValidateReportsEveryProblem(t *testing.T) {
	c := validConfig()
	c.ProxyServer = ""
	c.StateDir = "relative/state"
	c.Targets = []string{"a/b", "x", "x"}
	err := c.Validate()
	if err == nil {
		t.Fatal("Validate returned nil")
	}
	for _, want := range []string{
		"proxy server must not be empty",
		`state dir "relative/state" must be an absolute path`,
		`"a/b"`,
		`duplicate target "x"`,
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not mention %q:\n%v", want, err)
		}
	}
}

func TestValidateRejects(t *testing.T) {
	tests := map[string]struct {
		mutate func(*teleport.Config)
		want   string
	}{
		"join method":       {func(c *teleport.Config) { c.JoinMethod = "" }, `join method "" is not supported; it must be "bound_keypair" or "kubernetes"`},
		"join method token": {func(c *teleport.Config) { c.JoinMethod = "token" }, `join method "token" is not supported; it must be "bound_keypair" or "kubernetes"`},
		"join method iam":   {func(c *teleport.Config) { c.JoinMethod = "iam" }, `join method "iam" is not supported; it must be "bound_keypair" or "kubernetes"`},
		"join token":        {func(c *teleport.Config) { c.JoinToken = "" }, "join token must not be empty"},
		"diag addr":         {func(c *teleport.Config) { c.DiagAddr = "" }, "diag address must not be empty"},
		"no targets":        {func(c *teleport.Config) { c.Targets = nil }, "at least one target is required"},
		"empty state dir":   {func(c *teleport.Config) { c.StateDir = "" }, `state dir "" must be an absolute path`},
		"proxy URL":         {func(c *teleport.Config) { c.ProxyServer = "https://host:443" }, `proxy server "https://host:443" must be host:port`},
		"proxy no port":     {func(c *teleport.Config) { c.ProxyServer = "host" }, `proxy server "host" must be host:port`},
		"proxy empty host":  {func(c *teleport.Config) { c.ProxyServer = ":443" }, `proxy server ":443" must be host:port`},
		"proxy empty port":  {func(c *teleport.Config) { c.ProxyServer = "host:" }, `proxy server "host:" must be host:port`},
		"renewal = ttl":     {func(c *teleport.Config) { c.RenewalInterval = c.CredentialTTL }, "renewal interval"},
		"renewal > ttl":     {func(c *teleport.Config) { c.RenewalInterval = time.Hour }, "renewal interval"},
		"zero ttl":          {func(c *teleport.Config) { c.CredentialTTL = 0 }, "credential TTL 0s must be greater than 0"},
		"zero interval":     {func(c *teleport.Config) { c.RenewalInterval = 0 }, "renewal interval 0s must be greater than 0"},
		"negative interval": {func(c *teleport.Config) { c.RenewalInterval = -time.Minute }, "renewal interval -1m0s must be greater than 0"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			c := validConfig()
			tt.mutate(&c)
			err := c.Validate()
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Validate() = %v, want an error containing %q", err, tt.want)
			}
		})
	}
}

func TestValidateNonPositiveDurationsAreOwnProblems(t *testing.T) {
	c := validConfig()
	c.CredentialTTL = 0
	c.RenewalInterval = 0
	err := c.Validate()
	if err == nil {
		t.Fatal("Validate returned nil")
	}
	for _, want := range []string{"credential TTL", "renewal interval 0s must be greater than 0"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not mention %q:\n%v", want, err)
		}
	}
	if strings.Contains(err.Error(), "shorter than") {
		t.Errorf("ordering problem reported in addition to non-positive durations:\n%v", err)
	}
}
