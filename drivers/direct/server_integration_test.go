//go:build integration

package direct_test

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/giantswarm/access-prober/drivers/direct"
	"github.com/giantswarm/access-prober/internal/check"
	"github.com/giantswarm/access-prober/internal/driver"
	"github.com/giantswarm/access-prober/test/envtest"
)

// startDirect serves the driver's proxy over HTTP and its gRPC service on a
// loopback listener, and returns a client dialled to the gRPC side.
func startDirect(t *testing.T, targets []direct.Target) *driver.Client {
	t.Helper()

	hs := httptest.NewUnstartedServer(nil)
	srv, err := direct.New(targets, "http://"+hs.Listener.Addr().String(), "v-test")
	if err != nil {
		t.Fatal(err)
	}
	hs.Config.Handler = srv.Handler()
	hs.Start()
	t.Cleanup(hs.Close)

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gs := grpc.NewServer()
	srv.Register(gs)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)

	c, err := driver.Dial("direct", lis.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func TestInfoReportsKubeCapability(t *testing.T) {
	c := startDirect(t, nil)
	info, err := c.Info(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if info.BackendKind != "direct" || !info.Supports(check.CapabilityKube) || info.Supports(check.CapabilityNode) {
		t.Fatalf("got %+v", info)
	}
	if info.DriverVersion != "v-test" || !slices.Equal(info.Versions, []check.ComponentVersion{{Component: "direct", Version: "v-test"}}) {
		t.Fatalf("versions: got %+v", info)
	}
	if info.State != check.BackendHealthy {
		t.Fatalf("state: got %q", info.State)
	}
}

func TestKubeEndpointReachesTheTargetAPI(t *testing.T) {
	cfg := envtest.Start(t)
	c := startDirect(t, []direct.Target{{Ref: "k", Config: cfg}})
	ep, err := c.KubeEndpoint(context.Background(), "k")
	if err != nil {
		t.Fatal(err)
	}
	if ep.BearerToken == "" {
		t.Fatalf("endpoint carries no token: %+v", ep)
	}
	if len(ep.CAData) != 0 {
		t.Fatalf("endpoint carries a CA: %+v", ep)
	}
	cs := kubernetes.NewForConfigOrDie(ep)
	if _, err := cs.Discovery().ServerVersion(); err != nil {
		t.Fatalf("version through driver: %v", err)
	}
	if _, err := cs.CoreV1().Namespaces().Get(context.Background(), "default", metav1.GetOptions{}); err != nil {
		t.Fatalf("get through driver: %v", err)
	}
	// A query string survives the proxy (bodies are covered in server_test.go).
	list, err := cs.CoreV1().Namespaces().List(context.Background(), metav1.ListOptions{FieldSelector: "metadata.name=default"})
	if err != nil {
		t.Fatalf("list through driver: %v", err)
	}
	if len(list.Items) != 1 {
		t.Fatalf("field selector not honoured: got %d namespaces", len(list.Items))
	}
}

func TestKubeEndpointUnknownRef(t *testing.T) {
	c := startDirect(t, nil)
	_, err := c.KubeEndpoint(context.Background(), "nope")
	if status.Code(err) != codes.NotFound {
		t.Fatalf("got %v", err)
	}
}

func TestHandlerUnknownTargetIs404(t *testing.T) {
	srv, err := direct.New([]direct.Target{{Ref: "k", Config: &rest.Config{Host: "http://127.0.0.1:1"}}}, "http://example.invalid", "v")
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/targets/nope/version", nil)
	req.Header.Set("Authorization", "Bearer "+driverToken(t, srv))
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("got %d", rec.Code)
	}
}

func TestNewRejectsBadInput(t *testing.T) {
	cfg := &rest.Config{Host: "http://127.0.0.1:1"}
	cases := map[string]struct {
		targets []direct.Target
		url     string
	}{
		"duplicate ref": {[]direct.Target{{Ref: "a", Config: cfg}, {Ref: "a", Config: cfg}}, "http://x"},
		"empty ref":     {[]direct.Target{{Ref: "", Config: cfg}}, "http://x"},
		"ref with '/'":  {[]direct.Target{{Ref: "a/b", Config: cfg}}, "http://x"},
		"nil config":    {[]direct.Target{{Ref: "a"}}, "http://x"},
		"empty url":     {nil, ""},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := direct.New(tc.targets, tc.url, "v"); err == nil {
				t.Fatal("want error")
			}
		})
	}
}
