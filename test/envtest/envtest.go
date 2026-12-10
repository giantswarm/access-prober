//go:build integration

// Package envtest boots a local kube-apiserver and etcd for integration tests.
package envtest

import (
	"os"
	"path/filepath"
	"sync"
	"testing"

	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
)

func init() {
	// controller-runtime prints a warning with a stack trace when no logger
	// is set within 30s of start-up; a package of loop tests runs longer.
	ctrllog.SetLogger(ctrllog.Log.WithSink(ctrllog.NullLogSink{}))
}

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

// WriteKubeconfig writes a kubeconfig file for cfg, mode 0600, under
// t.TempDir() and returns its path. The file holds the throwaway control
// plane's client credentials.
func WriteKubeconfig(t *testing.T, cfg *rest.Config) string {
	t.Helper()
	const name = "envtest"
	kc := clientcmdapi.NewConfig()
	kc.Clusters[name] = &clientcmdapi.Cluster{
		Server:                   cfg.Host,
		CertificateAuthorityData: cfg.CAData,
	}
	kc.AuthInfos[name] = &clientcmdapi.AuthInfo{
		ClientCertificateData: cfg.CertData,
		ClientKeyData:         cfg.KeyData,
		Token:                 cfg.BearerToken,
		Username:              cfg.Username,
		Password:              cfg.Password,
	}
	kc.Contexts[name] = &clientcmdapi.Context{Cluster: name, AuthInfo: name}
	kc.CurrentContext = name

	data, err := clientcmd.Write(*kc)
	if err != nil {
		t.Fatalf("rendering kubeconfig: %v", err)
	}
	path := filepath.Join(t.TempDir(), "kubeconfig.yaml")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("writing kubeconfig: %v", err)
	}
	return path
}
