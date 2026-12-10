package teleport_test

import (
	"context"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/giantswarm/access-prober/drivers/teleport"
	"github.com/giantswarm/access-prober/drivers/teleport/teleporttest"
)

func TestLoopbackOnly(t *testing.T) {
	for _, addr := range []string{"127.0.0.1:9090", "[::1]:9090", "localhost:9090"} {
		if err := teleport.LoopbackOnly(addr); err != nil {
			t.Errorf("LoopbackOnly(%q) = %v, want nil", addr, err)
		}
	}
	for _, addr := range []string{":9090", "0.0.0.0:9090", "192.168.1.5:9090", "[::]:9090"} {
		if err := teleport.LoopbackOnly(addr); err == nil {
			t.Errorf("LoopbackOnly(%q) = nil, want an error", addr)
		}
	}
}

func TestStateDirMode(t *testing.T) {
	base := t.TempDir()

	missing := filepath.Join(base, "missing")
	if err := teleport.CheckStateDir(missing); err != nil {
		t.Fatalf("CheckStateDir(missing) = %v, want nil", err)
	}
	info, err := os.Stat(missing)
	if err != nil {
		t.Fatalf("state dir not created: %v", err)
	}
	if !info.IsDir() || info.Mode().Perm() != 0o700 {
		t.Errorf("created state dir has mode %s, want a 0700 directory", info.Mode())
	}

	open := filepath.Join(base, "open")
	if err := os.Mkdir(open, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(open, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := teleport.CheckStateDir(open); err == nil || !strings.Contains(err.Error(), "0755") {
		t.Errorf("CheckStateDir(0755 dir) = %v, want an error naming 0755", err)
	}

	file := filepath.Join(base, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := teleport.CheckStateDir(file); err == nil {
		t.Error("CheckStateDir(file) = nil, want an error")
	}
}

// stubListener is a net.Listener that only reports an address.
type stubListener struct{ addr net.Addr }

func (l stubListener) Accept() (net.Conn, error) { return nil, net.ErrClosed }
func (l stubListener) Close() error              { return nil }
func (l stubListener) Addr() net.Addr            { return l.addr }

func TestRunRefusesNonLoopbackListener(t *testing.T) {
	tbot := teleporttest.BuildFakeTbot(t)
	starts := filepath.Join(t.TempDir(), "starts")
	t.Setenv("FAKETBOT_MODE", "ok")
	t.Setenv("FAKETBOT_STARTS_FILE", starts)

	httpLis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = httpLis.Close() })

	cfg := validConfig()
	cfg.StateDir = filepath.Join(t.TempDir(), "state")
	cfg.DiagAddr = freeAddr(t)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err = teleport.Run(ctx, teleport.Options{
		Config:   cfg,
		TbotPath: tbot,
		Version:  "v-test",
		GRPC:     stubListener{addr: &net.TCPAddr{IP: net.ParseIP("192.0.2.1"), Port: 9090}},
		HTTP:     httpLis,
		Log:      slog.New(slog.DiscardHandler),
	})
	if err == nil || !strings.Contains(err.Error(), "192.0.2.1") {
		t.Fatalf("Run = %v, want an error naming 192.0.2.1", err)
	}
	if ctx.Err() != nil {
		t.Fatal("Run did not return before the deadline")
	}
	if n := countLines(t, starts); n != 0 {
		t.Errorf("fake tbot started %d times, want 0", n)
	}
}

// loopbackListener returns a listener on a free loopback port. Run owns it
// once it serves; closing it again is harmless.
func loopbackListener(t *testing.T) net.Listener {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	return l
}

// fakeRun prepares the fake tbot in mode and a config with a fresh state
// directory. It returns the config, the fake's path and its starts file.
func fakeRun(t *testing.T, mode string) (teleport.Config, string, string) {
	t.Helper()
	tbot := teleporttest.BuildFakeTbot(t)
	starts := filepath.Join(t.TempDir(), "starts")
	t.Setenv("FAKETBOT_MODE", mode)
	t.Setenv("FAKETBOT_STARTS_FILE", starts)
	cfg := validConfig()
	cfg.ProxyServer = "127.0.0.1:1" // the poller must never reach a real proxy
	cfg.StateDir = filepath.Join(t.TempDir(), "state")
	cfg.DiagAddr = freeAddr(t)
	return cfg, tbot, starts
}

// runSync runs Run and expects it to return at once with an error.
func runSync(t *testing.T, cfg teleport.Config, tbot string) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := teleport.Run(ctx, teleport.Options{
		Config:   cfg,
		TbotPath: tbot,
		Version:  "v-test",
		GRPC:     loopbackListener(t),
		HTTP:     loopbackListener(t),
		Log:      slog.New(slog.DiscardHandler),
	})
	if ctx.Err() != nil {
		t.Fatal("Run did not return before the deadline")
	}
	return err
}

// runInBackground runs Run until the test ends and waits until the fake has
// started once.
func runInBackground(t *testing.T, cfg teleport.Config, tbot, starts string) {
	t.Helper()
	opts := teleport.Options{
		Config:   cfg,
		TbotPath: tbot,
		Version:  "v-test",
		GRPC:     loopbackListener(t),
		HTTP:     loopbackListener(t),
		Log:      slog.New(slog.DiscardHandler),
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- teleport.Run(ctx, opts) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("Run: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("Run did not return after cancel")
		}
	})
	deadline := time.Now().Add(5 * time.Second)
	for countLines(t, starts) == 0 {
		select {
		case err := <-done:
			t.Fatalf("Run returned early: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("fake tbot not started after 5s")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func assertMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Errorf("%s has mode %04o, want %04o", path, got, want)
	}
}

func TestRunRefusesNonLoopbackDiagAddr(t *testing.T) {
	cfg, tbot, starts := fakeRun(t, "ok")
	cfg.DiagAddr = "192.0.2.1:9092"
	if err := runSync(t, cfg, tbot); err == nil || !strings.Contains(err.Error(), "192.0.2.1:9092") {
		t.Fatalf("Run = %v, want an error naming 192.0.2.1:9092", err)
	}
	if n := countLines(t, starts); n != 0 {
		t.Errorf("fake tbot started %d times, want 0", n)
	}
}

func TestRunRefusesTakenDiagAddr(t *testing.T) {
	cfg, tbot, starts := fakeRun(t, "ok")
	taken := loopbackListener(t)
	cfg.DiagAddr = taken.Addr().String()

	err := runSync(t, cfg, tbot)
	want := "tbot diagnostics address " + cfg.DiagAddr + " is already in use: another tbot or driver may still be running"
	if err == nil || err.Error() != want {
		t.Fatalf("Run = %v, want %q", err, want)
	}
	if n := countLines(t, starts); n != 0 {
		t.Errorf("fake tbot started %d times, want 0", n)
	}
}

func TestRunClearsOldKubeconfigs(t *testing.T) {
	cfg, tbot, starts := fakeRun(t, "exit")
	old := cfg.KubeconfigPath(0)
	if err := os.MkdirAll(filepath.Dir(old), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(old, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}

	runInBackground(t, cfg, tbot, starts)

	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Errorf("old kubeconfig still there (stat: %v)", err)
	}
	for i := range cfg.Targets {
		assertMode(t, cfg.OutputDir(i), 0o700)
	}
}

func TestRunWritesPrivateFiles(t *testing.T) {
	cfg, tbot, starts := fakeRun(t, "exit")
	if err := os.Mkdir(cfg.StateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg.TbotConfigPath(), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(cfg.TbotConfigPath(), 0o644); err != nil {
		t.Fatal(err)
	}

	runInBackground(t, cfg, tbot, starts)

	assertMode(t, cfg.TbotConfigPath(), 0o600)
	assertMode(t, cfg.StorageDir(), 0o700)
}
