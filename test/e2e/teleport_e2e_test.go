//go:build integration

package e2e_test

import (
	"bytes"
	"context"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/giantswarm/access-prober/drivers/teleport"
	"github.com/giantswarm/access-prober/drivers/teleport/teleporttest"
	"github.com/giantswarm/access-prober/internal/app"
	"github.com/giantswarm/access-prober/internal/config"
	"github.com/giantswarm/access-prober/test/envtest"
)

// tpTarget is a kube target of the teleport backend: name in the prober
// config, ref the driver knows it by.
type tpTarget struct{ name, ref string }

var eks = tpTarget{name: "eks", ref: "eks.example.com"}

func tpSeries(target, status string) string {
	return `access_prober_check_status{backend="tp",check="kube-api",client_kind="",client_version="",status="` +
		status + `",target="` + target + `",target_kind="kube",target_source="existing"}`
}

const (
	tpHealthy     = `access_prober_backend_state{backend="tp",state="healthy"} 1`
	tpRejected    = `access_prober_backend_state{backend="tp",state="rejected"} 1`
	tpUnreachable = `access_prober_backend_state{backend="tp",state="unreachable"} 1`
)

// hasProxyInfo reports whether m has the teleport backend_info series with the
// proxy version the ping server reports. driver_version sits between
// component and version, so they are matched separately.
func hasProxyInfo(m string) bool {
	for _, line := range strings.Split(m, "\n") {
		if strings.HasPrefix(line, `access_prober_backend_info{backend="tp",backend_kind="teleport"`) &&
			strings.Contains(line, `component="proxy",`) &&
			strings.Contains(line, `,version="18.11.13"}`) {
			return true
		}
	}
	return false
}

// teleportLoop is a running loop: envtest, the Teleport driver with the fake
// tbot, and app.Run.
type teleportLoop struct {
	metrics string           // address of the prober's /metrics
	ping    *httptest.Server // the proxy's /webapi/find
	log     *syncBuffer      // the prober's log
}

// syncBuffer is a bytes.Buffer safe for the logger and the test to share.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// startTeleportLoop runs the whole loop with the fake tbot in mode, for the
// given targets. Cleanup stops the prober, then the driver (and with it the
// fake tbot), then envtest.
func startTeleportLoop(t *testing.T, mode string, targets ...tpTarget) *teleportLoop {
	t.Helper()

	tbot := teleporttest.BuildFakeTbot(t)

	restCfg := envtest.Start(t)
	cs := kubernetes.NewForConfigOrDie(restCfg)
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "access-prober"}}
	if _, err := cs.CoreV1().Namespaces().Create(context.Background(), ns, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	t.Setenv("FAKETBOT_MODE", mode)
	t.Setenv("FAKETBOT_KUBECONFIG", envtest.WriteKubeconfig(t, restCfg))
	t.Setenv("FAKETBOT_STARTS_FILE", filepath.Join(t.TempDir(), "starts"))

	ping := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/webapi/find" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"server_version":"18.11.13"}`))
	}))
	t.Cleanup(ping.Close)

	stateDir := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	grpcLis := listenLoopback(t)
	httpLis := listenLoopback(t)

	refs := make([]string, 0, len(targets))
	ptargets := make([]config.Target, 0, len(targets))
	for _, tg := range targets {
		refs = append(refs, tg.ref)
		ptargets = append(ptargets, config.Target{
			Name: tg.name, Ref: tg.ref, Kind: "kube", Source: "existing",
			Params: map[string]string{"namespace": "access-prober"},
		})
	}

	ctx, cancel := context.WithCancel(context.Background())
	driverDone := make(chan struct{})
	var driverErr error
	go func() {
		defer close(driverDone)
		driverErr = teleport.Run(ctx, teleport.Options{
			Config: teleport.Config{
				ProxyServer:     strings.TrimPrefix(ping.URL, "https://"),
				JoinMethod:      "bound_keypair",
				JoinToken:       "access-prober-e2e",
				StateDir:        stateDir,
				DiagAddr:        freeLoopbackAddr(t),
				CredentialTTL:   20 * time.Minute,
				RenewalInterval: 5 * time.Minute,
				Targets:         refs,
			},
			TbotPath:     tbot,
			Version:      "v-e2e",
			GRPC:         grpcLis,
			HTTP:         httpLis,
			PingClient:   ping.Client(),
			PollInterval: 200 * time.Millisecond,
			Log:          slog.New(slog.DiscardHandler),
		})
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-driverDone:
			if driverErr != nil {
				t.Errorf("teleport.Run: %v", driverErr)
			}
		case <-time.After(15 * time.Second):
			t.Error("teleport.Run did not return after cancel")
		}
	})

	pcfg := config.Config{
		Interval:      2 * time.Second,
		Timeout:       time.Second,
		ListenAddress: "127.0.0.1:0",
		Backends: []config.Backend{{
			Name:    "tp",
			Driver:  config.Driver{Address: grpcLis.Addr().String()},
			Targets: ptargets,
		}},
	}
	appCtx, appCancel := context.WithCancel(context.Background())
	ready := make(chan string, 1)
	appDone := make(chan error, 1)
	appLog := &syncBuffer{}
	go func() { appDone <- app.Run(appCtx, pcfg, slog.New(slog.NewTextHandler(appLog, nil)), ready) }()
	t.Cleanup(func() {
		appCancel()
		// The test may already have taken app.Run's result; do not wait forever.
		select {
		case err := <-appDone:
			if err != nil {
				t.Errorf("app.Run: %v", err)
			}
		case <-time.After(15 * time.Second):
			t.Error("app.Run did not return after cancel")
		}
	})

	var addr string
	select {
	case addr = <-ready:
	case err := <-appDone:
		t.Fatalf("app.Run returned early: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("app.Run not ready")
	}
	select {
	case <-driverDone:
		t.Fatalf("teleport.Run returned early: %v", driverErr)
	default:
	}
	return &teleportLoop{metrics: addr, ping: ping, log: appLog}
}

func listenLoopback(t *testing.T) net.Listener {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	// Run owns the listener once it serves; closing it again is harmless.
	t.Cleanup(func() { _ = l.Close() })
	return l
}

// freeLoopbackAddr returns a loopback address nothing listens on right now.
func freeLoopbackAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	return addr
}

func TestTeleportLoop(t *testing.T) {
	loop := startTeleportLoop(t, "ok", eks)

	eventually(t, 20*time.Second, func() bool {
		m := scrape(t, loop.metrics)
		return strings.Contains(m, tpSeries("eks", "pass")+" 1") &&
			hasProxyInfo(m) &&
			strings.Contains(m, tpHealthy)
	})
}

func TestTeleportLoopSessionRefused(t *testing.T) {
	loop := startTeleportLoop(t, "session-unhealthy", eks)

	// A session that is not healthy skips nothing: the kubeconfig still works.
	eventually(t, 20*time.Second, func() bool {
		m := scrape(t, loop.metrics)
		return strings.Contains(m, tpRejected) &&
			strings.Contains(m, tpSeries("eks", "pass")+" 1")
	})
}

func TestTeleportLoopTbotCannotJoin(t *testing.T) {
	loop := startTeleportLoop(t, "exit", eks)

	eventually(t, 20*time.Second, func() bool {
		m := scrape(t, loop.metrics)
		return strings.Contains(m, `access_prober_driver_up{backend="tp"} 1`) &&
			strings.Contains(m, tpRejected) &&
			strings.Contains(m, tpSeries("eks", "fail")+" 1") &&
			strings.Contains(m, tpSeries("eks", "skipped")+" 0")
	})
}

func TestTeleportLoopOneTargetMissing(t *testing.T) {
	second := tpTarget{name: "second", ref: "second.example.com"}
	loop := startTeleportLoop(t, "target-unhealthy", eks, second)

	eventually(t, 20*time.Second, func() bool {
		m := scrape(t, loop.metrics)
		return strings.Contains(m, tpSeries("eks", "fail")+" 1") &&
			strings.Contains(m, tpSeries("second", "pass")+" 1") &&
			strings.Contains(m, tpHealthy)
	})
	// The failing probe's message carries tbot's reason for the target.
	eventually(t, 10*time.Second, func() bool {
		return failingProbeLogged(loop.log.String(), "eks", "fake: unable to fetch cluster")
	})
}

// failingProbeLogged reports whether log has a failing probe result for target
// whose message contains want.
func failingProbeLogged(log, target, want string) bool {
	for _, line := range strings.Split(log, "\n") {
		if strings.Contains(line, "probe result changed") && strings.Contains(line, "probe=tp/"+target+"/") &&
			strings.Contains(line, "status=fail") && strings.Contains(line, want) {
			return true
		}
	}
	return false
}

func TestTeleportLoopProxyUnreachable(t *testing.T) {
	loop := startTeleportLoop(t, "ok", eks)

	eventually(t, 20*time.Second, func() bool {
		return strings.Contains(scrape(t, loop.metrics), tpSeries("eks", "pass")+" 1")
	})

	loop.ping.Close()

	eventually(t, 20*time.Second, func() bool {
		m := scrape(t, loop.metrics)
		return strings.Contains(m, tpUnreachable) && hasProxyInfo(m)
	})
}
