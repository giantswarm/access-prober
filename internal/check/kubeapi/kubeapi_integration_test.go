//go:build integration

package kubeapi_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/giantswarm/access-prober/internal/check"
	"github.com/giantswarm/access-prober/internal/check/kubeapi"
	"github.com/giantswarm/access-prober/test/envtest"
)

type directBackend struct{ cfg *rest.Config }

func (directBackend) Name() string { return "direct" }
func (b directBackend) KubeEndpoint(context.Context, string) (*rest.Config, error) {
	return b.cfg, nil
}

type errBackend struct{ err error }

func (errBackend) Name() string { return "err" }
func (b errBackend) KubeEndpoint(context.Context, string) (*rest.Config, error) {
	return nil, b.err
}

func client(t *testing.T, cfg *rest.Config) kubernetes.Interface {
	t.Helper()
	cs, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return cs
}

func mustNamespace(t *testing.T, cfg *rest.Config, name string) {
	t.Helper()
	_, err := client(t, cfg).CoreV1().Namespaces().Create(context.Background(),
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
}

func mustConfigMap(t *testing.T, cfg *rest.Config, ns, name string) {
	t.Helper()
	_, err := client(t, cfg).CoreV1().ConfigMaps(ns).Create(context.Background(),
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name}, Data: map[string]string{"nonce": "stale"}},
		metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
}

func countConfigMaps(t *testing.T, cfg *rest.Config, ns, selector string) int {
	t.Helper()
	l, err := client(t, cfg).CoreV1().ConfigMaps(ns).List(context.Background(), metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		t.Fatal(err)
	}
	return len(l.Items)
}

func input(cfg *rest.Config, params map[string]string) check.Input {
	return check.Input{
		ProbeID: "b/k/kube-api",
		Backend: directBackend{cfg},
		Target:  check.Target{Name: "k", Ref: "k", Kind: "kube", Params: params},
	}
}

func TestKubeAPIPasses(t *testing.T) {
	cfg := envtest.Start(t)
	mustNamespace(t, cfg, "probe-ns")
	res := kubeapi.New().Run(context.Background(), input(cfg, map[string]string{"namespace": "probe-ns"}))
	if res.Status != check.StatusPass {
		t.Fatalf("got %+v", res)
	}
	if user, ok := strings.CutPrefix(res.Message, "ok as "); !ok || user == "" {
		t.Fatalf("message %q does not name the user", res.Message)
	}
	if _, ok := res.Observations["roundtrip_seconds"]; !ok {
		t.Fatal("no roundtrip_seconds")
	}
	if n := countConfigMaps(t, cfg, "probe-ns", "app.kubernetes.io/managed-by=access-prober"); n != 0 {
		t.Fatalf("%d probe objects left behind", n)
	}
}

func TestKubeAPIToleratesLeftoverObject(t *testing.T) {
	cfg := envtest.Start(t)
	mustNamespace(t, cfg, "probe-ns")
	in := input(cfg, map[string]string{"namespace": "probe-ns"})
	mustConfigMap(t, cfg, "probe-ns", kubeapi.ObjectName(in.ProbeID)) // as a crashed run would leave it
	if res := kubeapi.New().Run(context.Background(), in); res.Status != check.StatusPass {
		t.Fatalf("got %+v", res)
	}
}

func TestKubeAPIFailsWithStepName(t *testing.T) {
	cfg := envtest.Start(t) // namespace deliberately missing
	res := kubeapi.New().Run(context.Background(), input(cfg, map[string]string{"namespace": "missing"}))
	if res.Status != check.StatusFail || !strings.HasPrefix(res.Message, "write: ") {
		t.Fatalf("got %+v", res)
	}
}

func TestKubeAPIFailsOnUnexpectedIdentity(t *testing.T) {
	cfg := envtest.Start(t)
	mustNamespace(t, cfg, "probe-ns")
	res := kubeapi.New().Run(context.Background(),
		input(cfg, map[string]string{"namespace": "probe-ns", "expectUser": "someone-else"}))
	if res.Status != check.StatusFail || !strings.HasPrefix(res.Message, "identity: ") ||
		!strings.Contains(res.Message, "someone-else") {
		t.Fatalf("got %+v", res)
	}
	if n := countConfigMaps(t, cfg, "probe-ns", "app.kubernetes.io/managed-by=access-prober"); n != 0 {
		t.Fatalf("%d probe objects left behind", n)
	}
}

func TestKubeAPIFailsWhenEndpointErrors(t *testing.T) {
	res := kubeapi.New().Run(context.Background(), check.Input{
		ProbeID: "b/k/kube-api", Backend: errBackend{errors.New("boom")}, Target: check.Target{Name: "k", Ref: "k"},
	})
	if res.Status != check.StatusFail || res.Message != "endpoint: boom" {
		t.Fatalf("got %+v", res)
	}
}
