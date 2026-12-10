// Command faketbot is a test double for tbot. It behaves like tbot as far as
// the Teleport driver can see: it reads the rendered config, writes
// kubeconfigs into the output directories and serves /readyz.
//
// Environment:
//   - FAKETBOT_MODE: ok (default), exit, json-exit (JSON log lines, then exit 1),
//     session-unhealthy or target-unhealthy.
//   - FAKETBOT_KUBECONFIG: a file copied to kubeconfig.yaml in every healthy output directory.
//   - FAKETBOT_STARTS_FILE: a file that gets one line appended per start.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"sigs.k8s.io/yaml"
)

const (
	modeOK               = "ok"
	modeExit             = "exit"
	modeJSONExit         = "json-exit"
	modeSessionUnhealthy = "session-unhealthy"
	modeTargetUnhealthy  = "target-unhealthy"

	identityService = "identity"
	failingOutput   = "kube-0"

	statusHealthy   = "healthy"
	statusUnhealthy = "unhealthy"
)

type config struct {
	DiagAddr string `json:"diag_addr"`
	Outputs  []struct {
		Name        string `json:"name"`
		Destination struct {
			Path string `json:"path"`
		} `json:"destination"`
	} `json:"outputs"`
}

type service struct {
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
}

type readyz struct {
	Status   string             `json:"status"`
	PID      int                `json:"pid"`
	Services map[string]service `json:"services"`
}

func main() {
	if len(os.Args) < 2 {
		fail("usage: faketbot version | start -c <file>")
	}
	switch os.Args[1] {
	case "version":
		fmt.Println("Teleport v0.0.0-fake git:fake go1.0")
	case "start":
		if err := start(os.Args[2:]); err != nil {
			fail("fake: " + err.Error())
		}
	default:
		fail("fake: unknown command " + os.Args[1])
	}
}

func fail(msg string) {
	fmt.Fprintln(os.Stderr, msg)
	os.Exit(1)
}

func start(args []string) error {
	fs := flag.NewFlagSet("start", flag.ContinueOnError)
	configPath := fs.String("c", "", "config file")
	_ = fs.String("log-format", "", "ignored")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *configPath == "" {
		return errors.New("-c is required")
	}

	if path := os.Getenv("FAKETBOT_STARTS_FILE"); path != "" {
		if err := appendLine(path, fmt.Sprintf("start pid=%d", os.Getpid())); err != nil {
			return err
		}
	}

	mode := os.Getenv("FAKETBOT_MODE")
	if mode == "" {
		mode = modeOK
	}
	switch mode {
	case modeExit:
		fail("fake: join rejected")
	case modeJSONExit:
		fmt.Fprintln(os.Stderr, `{"timestamp":"2026-12-09T15:00:00-08:00","level":"info","caller":"a.go:1","message":"Task succeeded. Waiting interval","component":"tbot"}`)
		fmt.Fprintln(os.Stderr, `{"timestamp":"2026-12-09T15:00:01-08:00","level":"error","caller":"join/join.go:350","message":"Failed to join","component":"tbot","component":"tbot:identity","error":"generating host keys\n\taccess denied"}`)
		fmt.Fprintln(os.Stderr, `{"timestamp":"2026-12-09T15:00:02-08:00","level":"info","caller":"a.go:2","message":"shutting down","component":"tbot"}`)
		os.Exit(1)
	case modeOK, modeSessionUnhealthy, modeTargetUnhealthy:
	default:
		return fmt.Errorf("unknown FAKETBOT_MODE %q", mode)
	}

	data, err := os.ReadFile(*configPath)
	if err != nil {
		return err
	}
	var cfg config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return fmt.Errorf("parsing config: %w", err)
	}

	status := readyz{Status: statusHealthy, PID: os.Getpid(), Services: map[string]service{
		identityService: {Status: statusHealthy},
	}}
	if mode == modeSessionUnhealthy {
		status.Services[identityService] = service{Status: statusUnhealthy, Reason: "fake: renewal refused"}
	}
	kubeconfig := os.Getenv("FAKETBOT_KUBECONFIG")
	for _, o := range cfg.Outputs {
		if err := os.MkdirAll(o.Destination.Path, 0o700); err != nil {
			return err
		}
		if mode == modeTargetUnhealthy && o.Name == failingOutput {
			status.Services[o.Name] = service{Status: statusUnhealthy, Reason: "fake: unable to fetch cluster"}
			continue
		}
		status.Services[o.Name] = service{Status: statusHealthy}
		if kubeconfig != "" {
			if err := writeKubeconfig(kubeconfig, o.Destination.Path); err != nil {
				return err
			}
		}
	}
	for _, s := range status.Services {
		if s.Status != statusHealthy {
			status.Status = statusUnhealthy
		}
	}

	body, err := json.Marshal(status)
	if err != nil {
		return err
	}
	code := http.StatusOK
	if status.Status != statusHealthy {
		code = http.StatusServiceUnavailable
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_, _ = w.Write(body)
	})

	l, err := net.Listen("tcp", cfg.DiagAddr)
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdown)
	}()
	fmt.Printf("fake: started in mode %s, serving /readyz on %s\n", mode, l.Addr())
	if err := srv.Serve(l); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	fmt.Println("fake: stopped")
	return nil
}

func appendLine(path, line string) error {
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintln(f, line); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func writeKubeconfig(src, dir string) error {
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "kubeconfig.yaml"), data, 0o600)
}
