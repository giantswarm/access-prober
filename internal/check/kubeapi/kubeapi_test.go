package kubeapi_test

import (
	"context"
	"errors"
	"testing"

	"k8s.io/client-go/rest"

	"github.com/giantswarm/access-prober/internal/check"
	"github.com/giantswarm/access-prober/internal/check/kubeapi"
)

// refBackend records the target string it was asked for and fails.
type refBackend struct{ got *string }

func (refBackend) Name() string { return "ref" }
func (b refBackend) KubeEndpoint(_ context.Context, target string) (*rest.Config, error) {
	*b.got = target
	return nil, errors.New("not reachable")
}

func TestKubeAPIAsksForTheTargetRef(t *testing.T) {
	var got string
	kubeapi.New().Run(context.Background(), check.Input{
		ProbeID: "b/k/kube-api",
		Backend: refBackend{&got},
		Target:  check.Target{Name: "k", Ref: "k.example.com", Kind: "kube"},
	})
	if got != "k.example.com" {
		t.Fatalf("backend was asked for %q, want the ref", got)
	}
}

func TestClientConfigSetsUserAgentOnACopy(t *testing.T) {
	in := &rest.Config{Host: "http://127.0.0.1:1"}
	out := kubeapi.ClientConfig(in)
	if out.UserAgent != "access-prober/kube-api" {
		t.Fatalf("got %q", out.UserAgent)
	}
	if in.UserAgent != "" {
		t.Fatal("input config was mutated")
	}
	if out.Host != in.Host {
		t.Fatalf("host changed: %q", out.Host)
	}
}
