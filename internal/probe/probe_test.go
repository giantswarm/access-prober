package probe_test

import (
	"context"
	"slices"
	"testing"

	"github.com/giantswarm/access-prober/internal/check"
	"github.com/giantswarm/access-prober/internal/config"
	"github.com/giantswarm/access-prober/internal/probe"
)

type fake struct {
	name string
	kind string
}

func (f fake) Name() string                                  { return f.name }
func (f fake) TargetKind() string                            { return f.kind }
func (f fake) Requires() []check.Capability                  { return nil }
func (f fake) Run(context.Context, check.Input) check.Result { return check.Pass("") }

func idsOf(ps []probe.Probe) []string {
	ids := make([]string, 0, len(ps))
	for _, p := range ps {
		ids = append(ids, p.ID())
	}
	return ids
}

func TestExpandMatchesChecksToTargetsByKind(t *testing.T) {
	cfg := config.Config{Backends: []config.Backend{
		{Name: "b1", Targets: []config.Target{
			{Name: "k", Ref: "k.example.com", Kind: "kube", Source: "existing", ClientKind: "kube-agent", ClientVersion: "18.11.13",
				Params: map[string]string{"namespace": "x"}},
			{Name: "n", Kind: "node", Source: "existing"},
		}},
		{Name: "b2", Targets: []config.Target{{Name: "k", Kind: "kube", Source: "existing"}}},
	}}
	checks := []check.Check{fake{name: "kube-other", kind: "kube"}, fake{name: "kube-api", kind: "kube"}}

	got := probe.Expand(cfg, checks)

	want := []string{"b1/k/kube-api", "b1/k/kube-other", "b2/k/kube-api", "b2/k/kube-other"}
	if ids := idsOf(got); !slices.Equal(ids, want) {
		t.Fatalf("got %v", ids)
	}
	tgt := got[0].Target
	if tgt.Name != "k" || tgt.Ref != "k.example.com" || tgt.Kind != "kube" || tgt.Source != "existing" ||
		tgt.ClientKind != "kube-agent" || tgt.ClientVersion != "18.11.13" || tgt.Params["namespace"] != "x" {
		t.Fatalf("target not carried over: %+v", tgt)
	}
	if got[0].Backend != "b1" {
		t.Fatalf("backend = %q", got[0].Backend)
	}
}

func TestExpandCopiesParams(t *testing.T) {
	params := map[string]string{"namespace": "x"}
	cfg := config.Config{Backends: []config.Backend{
		{Name: "b", Targets: []config.Target{{Name: "k", Kind: "kube", Params: params}}},
	}}
	got := probe.Expand(cfg, []check.Check{fake{name: "c", kind: "kube"}})
	params["namespace"] = "changed"
	if got[0].Target.Params["namespace"] != "x" {
		t.Fatalf("params aliased: %v", got[0].Target.Params)
	}
}

func TestExpandUnmatchedKindYieldsNoProbes(t *testing.T) {
	cfg := config.Config{Backends: []config.Backend{
		{Name: "b", Targets: []config.Target{{Name: "n", Kind: "node"}}},
	}}
	if got := probe.Expand(cfg, []check.Check{fake{name: "c", kind: "kube"}}); len(got) != 0 {
		t.Fatalf("got %v", idsOf(got))
	}
}

func TestExpandDefaultsRefToName(t *testing.T) {
	cfg := config.Config{Backends: []config.Backend{
		{Name: "b", Targets: []config.Target{{Name: "k", Kind: "kube"}}},
	}}
	got := probe.Expand(cfg, []check.Check{fake{name: "c", kind: "kube"}})
	if len(got) != 1 {
		t.Fatalf("got %v", idsOf(got))
	}
	if got[0].Target.Ref != "k" {
		t.Fatalf("ref = %q, want the name %q", got[0].Target.Ref, "k")
	}
}
