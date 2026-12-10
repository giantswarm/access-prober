package teleport

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestCommandDiesWithTheDriver(t *testing.T) {
	s := NewSupervisor("/path/to/tbot", "/state/tbot.yaml", slog.New(slog.DiscardHandler))
	cmd := s.command(io.Discard, io.Discard)
	attr := cmd.SysProcAttr
	if attr == nil {
		t.Fatal("SysProcAttr is nil")
	}
	if !attr.Setpgid {
		t.Error("Setpgid = false, want true")
	}
	if attr.Pdeathsig != syscall.SIGTERM {
		t.Errorf("Pdeathsig = %v, want SIGTERM", attr.Pdeathsig)
	}
	if got := strings.Join(cmd.Args, " "); got != "/path/to/tbot start -c /state/tbot.yaml --log-format json" {
		t.Errorf("Args = %q", got)
	}
}

// A child that ignores SIGTERM, together with the grandchild it started in its
// process group, is killed killAfter after the cancel.
func TestStopKillsAGroupThatIgnoresTerm(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "grandchild.pid")
	script := filepath.Join(dir, "tbot")
	const body = "#!/bin/sh\n" +
		"trap '' TERM\n" +
		"sleep 300 &\n" +
		"echo $! > \"$GRANDCHILD_PID_FILE.tmp\"\n" +
		"mv \"$GRANDCHILD_PID_FILE.tmp\" \"$GRANDCHILD_PID_FILE\"\n" +
		"wait\n"
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GRANDCHILD_PID_FILE", pidFile)

	s := NewSupervisor(script, filepath.Join(dir, "tbot.yaml"), slog.New(slog.DiscardHandler))
	s.killAfter = 2 * time.Second
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.Run(ctx)
	}()

	var pid int
	deadline := time.Now().Add(5 * time.Second)
	for {
		if data, err := os.ReadFile(pidFile); err == nil {
			if pid, err = strconv.Atoi(strings.TrimSpace(string(data))); err != nil {
				t.Fatalf("grandchild pid %q: %v", data, err)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("grandchild not started after 5s")
		}
		time.Sleep(20 * time.Millisecond)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(7 * time.Second):
		t.Fatal("Run did not return within 7s of cancel")
	}

	deadline = time.Now().Add(2 * time.Second)
	for {
		err := syscall.Kill(pid, 0)
		if errors.Is(err, syscall.ESRCH) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("grandchild %d still exists after Run returned (kill 0: %v)", pid, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
