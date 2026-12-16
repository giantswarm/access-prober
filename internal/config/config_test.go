package config_test

import (
	"strings"
	"testing"
	"time"

	"github.com/giantswarm/access-prober/internal/config"
)

func TestParseAppliesDefaults(t *testing.T) {
	cfg, err := config.Parse([]byte(`
backends:
  - name: local
    driver: {address: "127.0.0.1:9090"}
    targets:
      - {name: demo, kind: kube}
`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Interval != 30*time.Second || cfg.Timeout != 20*time.Second || cfg.ListenAddress != ":8080" {
		t.Fatalf("got %+v", cfg)
	}
	if got := cfg.Backends[0].Targets[0].Source; got != "existing" {
		t.Fatalf("source = %q", got)
	}
}

func TestParseFullFile(t *testing.T) {
	cfg, err := config.Parse([]byte(`
interval: 1m
timeout: 5s
listenAddress: ":9999"
backends:
  - name: local
    driver:
      address: 127.0.0.1:9090
    targets:
      - name: demo
        kind: node
        source: existing
        clientKind: kubectl
        clientVersion: "1.30"
        params:
          namespace: access-prober
`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Interval != time.Minute || cfg.Timeout != 5*time.Second || cfg.ListenAddress != ":9999" {
		t.Fatalf("got %+v", cfg)
	}
	b := cfg.Backends[0]
	tg := b.Targets[0]
	if b.Name != "local" || b.Driver.Address != "127.0.0.1:9090" || tg.Kind != "node" ||
		tg.ClientKind != "kubectl" || tg.ClientVersion != "1.30" || tg.Params["namespace"] != "access-prober" {
		t.Fatalf("got %+v", cfg)
	}
}

func TestParseReportsEveryProblem(t *testing.T) {
	_, err := config.Parse([]byte(`
interval: 10s
timeout: 10s
backends:
  - name: Local
    driver: {address: ""}
    targets:
      - {name: demo, kind: pod}
      - {name: demo, kind: kube, source: managed}
`))
	if err == nil {
		t.Fatal("no error")
	}
	for _, want := range []string{"timeout", "Local", "address", "pod", "duplicate target", "needs clientKind"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not mention %q: %v", want, err)
		}
	}
}

func TestParseRejectsUnknownKeys(t *testing.T) {
	_, err := config.Parse([]byte("intervall: 30s\nbackends: []\n"))
	if err == nil || !strings.Contains(err.Error(), "intervall") {
		t.Fatalf("got %v", err)
	}
}

func TestParseRejectsNoBackendsDuplicateBackendsAndBadDurations(t *testing.T) {
	_, err := config.Parse([]byte("backends: []\n"))
	if err == nil || !strings.Contains(err.Error(), "at least one backend") {
		t.Fatalf("got %v", err)
	}
	_, err = config.Parse([]byte(`
interval: soon
backends:
  - {name: a, driver: {address: x}, targets: []}
  - {name: a, driver: {address: x}, targets: []}
`))
	if err == nil || !strings.Contains(err.Error(), "soon") || !strings.Contains(err.Error(), "duplicate backend") {
		t.Fatalf("got %v", err)
	}
}

func TestParseDefaultsRefToName(t *testing.T) {
	cfg, err := config.Parse([]byte(`
backends:
  - name: local
    driver: {address: "127.0.0.1:9090"}
    targets:
      - {name: demo, kind: kube}
      - {name: empty, kind: kube, ref: ""}
`))
	if err != nil {
		t.Fatal(err)
	}
	for _, tg := range cfg.Backends[0].Targets {
		if tg.Ref != tg.Name {
			t.Errorf("target %q: ref = %q, want the name", tg.Name, tg.Ref)
		}
	}
}

func TestParseKeepsFreeFormRef(t *testing.T) {
	cfg, err := config.Parse([]byte(`
backends:
  - name: local
    driver: {address: "127.0.0.1:9090"}
    targets:
      - {name: node-1, kind: node, ref: node-1.example.com}
`))
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Backends[0].Targets[0].Ref; got != "node-1.example.com" {
		t.Fatalf("ref = %q", got)
	}
}

func TestLoadReadsFile(t *testing.T) {
	if _, err := config.Load("testdata/does-not-exist.yaml"); err == nil {
		t.Fatal("no error for missing file")
	}
}

func TestParseInstance(t *testing.T) {
	base := "backends:\n  - name: b\n    driver: {address: \"127.0.0.1:9090\"}\n"
	cfg, err := config.Parse([]byte("instance: cluster-a\n" + base))
	if err != nil || cfg.Instance != "cluster-a" {
		t.Fatalf("got %q, %v", cfg.Instance, err)
	}
	if cfg, err := config.Parse([]byte(base)); err != nil || cfg.Instance != "" {
		t.Fatalf("no instance: got %q, %v", cfg.Instance, err)
	}
	if _, err := config.Parse([]byte("instance: Bad_Name\n" + base)); err == nil || !strings.Contains(err.Error(), "instance") {
		t.Fatalf("want an error naming instance, got %v", err)
	}
}

func TestParseManagedTarget(t *testing.T) {
	cfg, err := config.Parse([]byte(`
backends:
  - name: b
    driver: {address: "127.0.0.1:9090"}
    targets:
      - {name: tka-0-13-0, ref: access-prober-x-tka-0-13-0, kind: kube, source: managed, clientKind: teleport-kube-agent, clientVersion: 18.11.12}
`))
	if err != nil {
		t.Fatal(err)
	}
	got := cfg.Backends[0].Targets[0]
	if got.Source != "managed" || got.ClientVersion != "18.11.12" {
		t.Fatalf("target = %+v", got)
	}
}

func TestParseManagedTargetNeedsClient(t *testing.T) {
	_, err := config.Parse([]byte(`
backends:
  - name: b
    driver: {address: "127.0.0.1:9090"}
    targets:
      - {name: demo, kind: kube, source: managed}
`))
	if err == nil || !strings.Contains(err.Error(), `source "managed" needs clientKind and clientVersion`) {
		t.Fatalf("err = %v", err)
	}
}

func TestParseUnknownSource(t *testing.T) {
	_, err := config.Parse([]byte(`
backends:
  - name: b
    driver: {address: "127.0.0.1:9090"}
    targets:
      - {name: demo, kind: kube, source: discovered}
`))
	if err == nil || !strings.Contains(err.Error(), `source "discovered" is not supported, only "existing" or "managed"`) {
		t.Fatalf("err = %v", err)
	}
}
