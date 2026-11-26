package app_test

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/giantswarm/access-prober/internal/app"
	"github.com/giantswarm/access-prober/internal/config"
)

const wait = 10 * time.Second

// testConfig points the prober at a driver address where nothing listens, so
// every round reports the backend as down.
func testConfig(listen string) config.Config {
	return config.Config{
		Interval:      200 * time.Millisecond,
		Timeout:       100 * time.Millisecond,
		ListenAddress: listen,
		Backends: []config.Backend{{
			Name:   "nobody",
			Driver: config.Driver{Address: "127.0.0.1:1"},
			Targets: []config.Target{{
				Name: "t", Ref: "t", Kind: "kube", Source: "existing",
			}},
		}},
	}
}

// start runs app.Run in the background and returns a function that cancels it
// and returns its result.
func start(t *testing.T, cfg config.Config, ready chan<- string) (stop func() error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- app.Run(ctx, cfg, slog.New(slog.DiscardHandler), ready) }()
	t.Cleanup(cancel)
	return func() error {
		cancel()
		select {
		case err := <-done:
			return err
		case <-time.After(wait):
			t.Fatal("app.Run did not return after ctx was cancelled")
			return nil
		}
	}
}

func get(addr, path string) (int, string) {
	resp, err := http.Get("http://" + addr + path)
	if err != nil {
		return 0, ""
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func eventually(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(wait)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("condition not met within %s", wait)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestRunReturnsErrorWhenListenAddressIsInUse(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lis.Close() }()

	done := make(chan error, 1)
	go func() {
		done <- app.Run(context.Background(), testConfig(lis.Addr().String()), slog.New(slog.DiscardHandler), nil)
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("want an error")
		}
	case <-time.After(wait):
		t.Fatal("app.Run hung on a bind error")
	}
}

func TestRunWithNilReadyReturnsNilOnCancel(t *testing.T) {
	stop := start(t, testConfig("127.0.0.1:0"), nil)
	time.Sleep(300 * time.Millisecond) // let a round run; not an assertion
	if err := stop(); err != nil {
		t.Fatalf("got %v", err)
	}
}

func TestRunWithUnreadUnbufferedReadyStillShutsDownCleanly(t *testing.T) {
	stop := start(t, testConfig("127.0.0.1:0"), make(chan string))
	time.Sleep(300 * time.Millisecond) // let a round run; not an assertion
	if err := stop(); err != nil {
		t.Fatalf("got %v", err)
	}
}

func TestRunServesHealthzAndMetrics(t *testing.T) {
	ready := make(chan string, 1)
	stop := start(t, testConfig("127.0.0.1:0"), ready)

	var addr string
	select {
	case addr = <-ready:
	case <-time.After(wait):
		t.Fatal("no ready address")
	}

	eventually(t, func() bool {
		code, _ := get(addr, "/healthz")
		return code == http.StatusOK
	})
	eventually(t, func() bool {
		_, m := get(addr, "/metrics")
		return strings.Contains(m, `access_prober_driver_up{backend="nobody"} 0`)
	})
	if err := stop(); err != nil {
		t.Fatalf("got %v", err)
	}
}

// syncBuffer is a bytes.Buffer safe for concurrent log calls.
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

func TestRunLogsProbeSummaryAndTargetsWithoutProbes(t *testing.T) {
	cfg := testConfig("127.0.0.1:0")
	cfg.Backends[0].Targets = append(cfg.Backends[0].Targets, config.Target{Name: "n", Ref: "n", Kind: "node", Source: "existing"})

	var buf syncBuffer
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ready := make(chan string, 1)
	done := make(chan error, 1)
	go func() { done <- app.Run(ctx, cfg, slog.New(slog.NewTextHandler(&buf, nil)), ready) }()
	select {
	case <-ready:
	case err := <-done:
		t.Fatalf("app.Run returned early: %v", err)
	case <-time.After(wait):
		t.Fatal("no ready address")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("got %v", err)
	}

	var summary, noProbes []string
	for line := range strings.SplitSeq(buf.String(), "\n") {
		if strings.Contains(line, "backends=") {
			summary = append(summary, line)
		}
		if strings.Contains(line, "level=WARN") && strings.Contains(line, "no probes") {
			noProbes = append(noProbes, line)
		}
	}
	if len(summary) != 1 || !strings.Contains(summary[0], "level=INFO") ||
		!strings.Contains(summary[0], "backends=1") || !strings.Contains(summary[0], "targets=2") || !strings.Contains(summary[0], "probes=1") {
		t.Fatalf("summary lines %q in log:\n%s", summary, buf.String())
	}
	if len(noProbes) != 1 {
		t.Fatalf("no-probes lines %q in log:\n%s", noProbes, buf.String())
	}
	for _, want := range []string{"backend=nobody", "target=n", "kind=node"} {
		if !strings.Contains(noProbes[0], want) {
			t.Errorf("no-probes line lacks %q: %s", want, noProbes[0])
		}
	}
}
