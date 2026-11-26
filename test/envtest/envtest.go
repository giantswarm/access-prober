//go:build integration

// Package envtest boots a local kube-apiserver and etcd for integration tests.
package envtest

import (
	"sync"
	"testing"

	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// Start boots a local kube-apiserver and etcd and stops them at test cleanup.
// It needs KUBEBUILDER_ASSETS to point at the control plane binaries.
func Start(t *testing.T) *rest.Config {
	t.Helper()
	env := &envtest.Environment{}
	cfg, err := env.Start()
	if err != nil {
		t.Fatalf("start envtest: %v", err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Errorf("stop envtest: %v", err)
		}
	})
	return cfg
}

// StartStoppable is like Start but also returns a function that stops the
// control plane early, so a test can take the API away while it runs.
// The stop function is safe to call more than once; cleanup stops it too.
func StartStoppable(t *testing.T) (*rest.Config, func()) {
	t.Helper()
	env := &envtest.Environment{}
	cfg, err := env.Start()
	if err != nil {
		t.Fatalf("start envtest: %v", err)
	}
	var once sync.Once
	stop := func() {
		once.Do(func() {
			if err := env.Stop(); err != nil {
				t.Errorf("stop envtest: %v", err)
			}
		})
	}
	t.Cleanup(stop)
	return cfg, stop
}
