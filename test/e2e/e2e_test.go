//go:build integration

// Package e2e runs the whole loop in one process: a real Kubernetes API
// (envtest), the direct driver over gRPC, and the prober's app.Run.
package e2e_test

import (
	"context"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/giantswarm/access-prober/drivers/direct"
	"github.com/giantswarm/access-prober/internal/app"
	"github.com/giantswarm/access-prober/internal/config"
	"github.com/giantswarm/access-prober/test/envtest"
)

// demoRef is the ref the driver knows target "demo" by. It differs from the
// name, so the test fails if the two are ever confused.
const demoRef = "demo.example.com"

func series(status string) string {
	return `access_prober_check_status{backend="local",check="kube-api",client_kind="",client_version="",status="` +
		status + `",target="demo",target_kind="kube",target_source="existing"}`
}

func eventually(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("condition not met within %s", timeout)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func scrape(t *testing.T, addr string) string {
	t.Helper()
	resp, err := http.Get("http://" + addr + "/metrics")
	if err != nil {
		return ""
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return ""
	}
	return string(b)
}

// testDriver is a direct driver whose gRPC server can be stopped and started
// again on the same address.
type testDriver struct {
	t    *testing.T
	srv  *direct.Server
	addr string // gRPC address, fixed for the whole test
	gs   *grpc.Server
}

// stop stops the gRPC server; the HTTP proxy stays up.
func (d *testDriver) stop() { d.gs.Stop() }

// serve starts a new gRPC server on d.addr.
func (d *testDriver) serve() {
	d.t.Helper()
	lis, err := net.Listen("tcp", d.addr)
	if err != nil {
		d.t.Fatal(err)
	}
	gs := grpc.NewServer()
	d.srv.Register(gs)
	go func() { _ = gs.Serve(lis) }()
	d.t.Cleanup(gs.Stop)
	d.gs = gs
}

// startDriver serves a direct driver for target demoRef on loopback ports. The
// gRPC port is chosen once, so a restarted server comes back on the same
// address.
func startDriver(t *testing.T, cfg *rest.Config) *testDriver {
	t.Helper()

	httpLis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv, err := direct.New([]direct.Target{{Ref: demoRef, Config: cfg}}, "http://"+httpLis.Addr().String(), "v-e2e")
	if err != nil {
		t.Fatal(err)
	}
	hs := &http.Server{Handler: srv.Handler(), ReadHeaderTimeout: time.Second}
	go func() { _ = hs.Serve(httpLis) }()
	t.Cleanup(func() { _ = hs.Close() })

	// Pick a free port, then release it so serve can bind it (again).
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	d := &testDriver{t: t, srv: srv, addr: free.Addr().String()}
	if err := free.Close(); err != nil {
		t.Fatal(err)
	}
	d.serve()
	return d
}

// startProber creates the namespace, starts the driver and runs app.Run; it
// returns the metrics address and the driver.
func startProber(t *testing.T, cfg *rest.Config) (string, *testDriver) {
	t.Helper()

	cs := kubernetes.NewForConfigOrDie(cfg)
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "access-prober"}}
	if _, err := cs.CoreV1().Namespaces().Create(context.Background(), ns, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	d := startDriver(t, cfg)

	pcfg := config.Config{
		Interval:      2 * time.Second,
		Timeout:       time.Second,
		ListenAddress: "127.0.0.1:0",
		Backends: []config.Backend{{
			Name:   "local",
			Driver: config.Driver{Address: d.addr},
			Targets: []config.Target{{
				Name: "demo", Ref: demoRef, Kind: "kube", Source: "existing",
				Params: map[string]string{"namespace": "access-prober"},
			}},
		}},
	}

	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan string, 1)
	done := make(chan error, 1)
	go func() { done <- app.Run(ctx, pcfg, slog.New(slog.DiscardHandler), ready) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("app.Run: %v", err)
		}
	})

	select {
	case addr := <-ready:
		return addr, d
	case err := <-done:
		t.Fatalf("app.Run returned early: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("app.Run not ready")
	}
	return "", nil
}

func TestLoopEndToEnd(t *testing.T) {
	addr, d := startProber(t, envtest.Start(t))

	eventually(t, 15*time.Second, func() bool {
		m := scrape(t, addr)
		return strings.Contains(m, series("pass")+" 1") &&
			strings.Contains(m, `access_prober_driver_up{backend="local"} 1`) &&
			strings.Contains(m, `access_prober_backend_info{backend="local",backend_kind="direct"`) &&
			strings.Contains(m, `access_prober_backend_state{backend="local",state="healthy"} 1`)
	})

	d.stop() // the gRPC server goes away

	eventually(t, 15*time.Second, func() bool {
		m := scrape(t, addr)
		return strings.Contains(m, series("skipped")+" 1") &&
			strings.Contains(m, series("pass")+" 0") &&
			strings.Contains(m, series("fail")+" 0") &&
			strings.Contains(m, `access_prober_driver_up{backend="local"} 0`) &&
			strings.Contains(m, `access_prober_backend_state{backend="local",state="unknown"} 1`)
	})

	d.serve() // the driver comes back on the same address

	eventually(t, 15*time.Second, func() bool {
		m := scrape(t, addr)
		return strings.Contains(m, series("pass")+" 1") &&
			strings.Contains(m, series("skipped")+" 0") &&
			strings.Contains(m, `access_prober_driver_up{backend="local"} 1`) &&
			strings.Contains(m, `access_prober_backend_state{backend="local",state="healthy"} 1`)
	})
}

func TestLoopReportsFailWhenTargetAPIIsDown(t *testing.T) {
	// The driver's reverse proxy logs every refused connection through the
	// standard logger once the API is gone; that is expected here.
	log.SetOutput(io.Discard)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	cfg, stopAPI := envtest.StartStoppable(t)
	addr, _ := startProber(t, cfg)

	eventually(t, 15*time.Second, func() bool {
		return strings.Contains(scrape(t, addr), series("pass")+" 1")
	})

	stopAPI() // the driver stays up, the target API goes away

	eventually(t, 15*time.Second, func() bool {
		m := scrape(t, addr)
		return strings.Contains(m, series("fail")+" 1") && strings.Contains(m, series("pass")+" 0")
	})
}
