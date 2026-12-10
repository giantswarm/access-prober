package teleport_test

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/giantswarm/access-prober/drivers/teleport"
	"github.com/giantswarm/access-prober/drivers/teleport/teleporttest"
)

// freeAddr returns a loopback address nothing listens on right now.
func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := l.Addr().String()
	if err := l.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	return addr
}

// writeFakeConfig writes a tbot config with one output and returns its path.
func writeFakeConfig(t *testing.T, diagAddr string) string {
	t.Helper()
	dir := t.TempDir()
	cfg := "diag_addr: " + diagAddr + "\n" +
		"outputs:\n" +
		"  - name: " + teleport.OutputName(0) + "\n" +
		"    destination: {type: directory, path: " + filepath.Join(dir, "kube", "0") + "}\n"
	path := filepath.Join(dir, "tbot.yaml")
	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		t.Fatalf("writing config: %v", err)
	}
	return path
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

func countLines(t *testing.T, path string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	return strings.Count(string(data), "\n")
}

// startSupervisor runs s in the background; the returned channel is closed
// when Run returns. Cleanup cancels and waits.
func startSupervisor(t *testing.T, s *teleport.Supervisor) (context.CancelFunc, <-chan struct{}) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("Run did not return after cleanup cancel")
		}
	})
	return cancel, done
}

func TestRestartsAfterExit(t *testing.T) {
	fake := teleporttest.BuildFakeTbot(t)
	starts := filepath.Join(t.TempDir(), "starts")
	t.Setenv("FAKETBOT_MODE", "exit")
	t.Setenv("FAKETBOT_STARTS_FILE", starts)

	logs := &syncBuffer{}
	log := slog.New(slog.NewTextHandler(logs, nil))
	s := teleport.NewSupervisor(fake, writeFakeConfig(t, freeAddr(t)), log)
	_, done := startSupervisor(t, s)

	deadline := time.Now().Add(5 * time.Second)
	for {
		_, exits, lastExit := s.Status()
		if countLines(t, starts) >= 2 && exits >= 2 {
			if !strings.Contains(lastExit, "fake: join rejected") {
				t.Errorf("lastExit = %q, want it to contain %q", lastExit, "fake: join rejected")
			}
			if len([]rune(lastExit)) > 200 {
				t.Errorf("lastExit is %d characters, want at most 200", len([]rune(lastExit)))
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("after 5s: starts=%d exits=%d lastExit=%q", countLines(t, starts), exits, lastExit)
		}
		time.Sleep(50 * time.Millisecond)
	}

	select {
	case <-done:
		t.Fatal("Run returned although the context was not cancelled")
	default:
	}

	out := logs.String()
	if !strings.Contains(out, "fake: join rejected") || !strings.Contains(out, "component=tbot") {
		t.Errorf("child stderr not logged with component=tbot; log:\n%s", out)
	}
}

func TestStopsTheChild(t *testing.T) {
	fake := teleporttest.BuildFakeTbot(t)
	t.Setenv("FAKETBOT_MODE", "ok")
	diag := freeAddr(t)

	s := teleport.NewSupervisor(fake, writeFakeConfig(t, diag), slog.New(slog.NewTextHandler(io.Discard, nil)))
	cancel, done := startSupervisor(t, s)

	deadline := time.Now().Add(5 * time.Second)
	for {
		running, _, _ := s.Status()
		if running && readyzAnswers(diag) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("child not running and serving /readyz after 5s (running=%v)", running)
		}
		time.Sleep(50 * time.Millisecond)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(6 * time.Second):
		t.Fatal("Run did not return within 6s of cancel")
	}

	if running, _, _ := s.Status(); running {
		t.Error("Status reports running after Run returned")
	}
	if conn, err := net.DialTimeout("tcp", diag, time.Second); err == nil {
		_ = conn.Close()
		t.Errorf("something still listens on %s", diag)
	}
}

func TestCancelDuringBackoff(t *testing.T) {
	fake := teleporttest.BuildFakeTbot(t)
	t.Setenv("FAKETBOT_MODE", "exit")

	s := teleport.NewSupervisor(fake, writeFakeConfig(t, freeAddr(t)), slog.New(slog.DiscardHandler))
	cancel, done := startSupervisor(t, s)

	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, exits, _ := s.Status(); exits >= 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("fake tbot did not exit within 5s")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// The first restart delay is 1s; the supervisor is now waiting it out.
	cancel()
	select {
	case <-done:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("Run did not return within 500ms of a cancel during the backoff")
	}
}

func readyzAnswers(addr string) bool {
	c := &http.Client{Timeout: time.Second}
	resp, err := c.Get("http://" + addr + "/readyz")
	if err != nil {
		return false
	}
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func TestTbotVersion(t *testing.T) {
	fake := teleporttest.BuildFakeTbot(t)
	got, err := teleport.TbotVersion(context.Background(), fake)
	if err != nil {
		t.Fatalf("TbotVersion: %v", err)
	}
	if got != "v0.0.0-fake" {
		t.Errorf("TbotVersion = %q, want %q", got, "v0.0.0-fake")
	}

	if _, err := teleport.TbotVersion(context.Background(), filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Error("TbotVersion of a missing path returned no error")
	}
}

func TestExitDescriptionUsesTheLastWarningOrError(t *testing.T) {
	fake := teleporttest.BuildFakeTbot(t)
	t.Setenv("FAKETBOT_MODE", "json-exit")

	logs := &syncBuffer{}
	s := teleport.NewSupervisor(fake, writeFakeConfig(t, freeAddr(t)), slog.New(slog.NewTextHandler(logs, nil)))
	startSupervisor(t, s)

	deadline := time.Now().Add(5 * time.Second)
	for {
		_, exits, lastExit := s.Status()
		if exits >= 1 {
			for _, want := range []string{"Failed to join: generating host keys access denied", "exit code 1"} {
				if !strings.Contains(lastExit, want) {
					t.Errorf("lastExit = %q, want it to contain %q", lastExit, want)
				}
			}
			for _, bad := range []string{"Task succeeded", "shutting down"} {
				if strings.Contains(lastExit, bad) {
					t.Errorf("lastExit = %q, must not contain %q", lastExit, bad)
				}
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no exit after 5s; lastExit=%q", lastExit)
		}
		time.Sleep(50 * time.Millisecond)
	}
	if out := logs.String(); !strings.Contains(out, "tbot_component=tbot:identity") {
		t.Errorf("JSON record not re-emitted with tbot_component; log:\n%s", out)
	}
}
