package teleport

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"time"

	"google.golang.org/grpc"
)

const (
	defaultPollInterval = 10 * time.Second
	shutdownTimeout     = 5 * time.Second
	readHeaderTimeout   = 10 * time.Second
	diagDialTimeout     = 500 * time.Millisecond
)

// Options is everything Run needs.
type Options struct {
	Config       Config
	TbotPath     string
	Version      string
	GRPC, HTTP   net.Listener
	PingClient   *http.Client  // nil: system roots
	PollInterval time.Duration // 0 or less: 10s
	Log          *slog.Logger
}

// Run checks the options, refuses a tbot diagnostics address that is already
// in use, replaces the output directories of an earlier run with empty ones,
// writes tbot.yaml (0600), then runs the supervisor, the poller and both
// servers until ctx is done. It stops the servers, then tbot.
//
// Run returns its start-up errors before it starts tbot or serves anything;
// the listeners are then still the caller's to close. Once Run serves, it owns
// both listeners and closes them when it stops the servers. Run returns nil
// on a clean shutdown and an error if a server fails.
func Run(ctx context.Context, o Options) error {
	cfg := o.Config
	if err := cfg.Validate(); err != nil {
		return fmt.Errorf("invalid teleport config: %w", err)
	}
	if o.GRPC == nil || o.HTTP == nil {
		return errors.New("both a gRPC and an HTTP listener are required")
	}
	for _, a := range []struct{ name, addr string }{
		{"gRPC listener", o.GRPC.Addr().String()},
		{"HTTP listener", o.HTTP.Addr().String()},
		{"tbot diag address", cfg.DiagAddr},
	} {
		if err := LoopbackOnly(a.addr); err != nil {
			return fmt.Errorf("%s: %w", a.name, err)
		}
	}
	if err := CheckStateDir(cfg.StateDir); err != nil {
		return err
	}
	// tbot does not create a missing storage directory.
	if err := os.MkdirAll(cfg.StorageDir(), 0o700); err != nil {
		return fmt.Errorf("creating tbot storage directory: %w", err)
	}
	if err := diagAddrFree(cfg.DiagAddr); err != nil {
		return err
	}
	if err := resetOutputDirs(cfg); err != nil {
		return err
	}
	log := o.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	tbotVersion, err := TbotVersion(ctx, o.TbotPath)
	if err != nil {
		return err
	}
	log.Info("found tbot", "path", o.TbotPath, "version", tbotVersion)

	rendered, err := RenderTbotConfig(cfg)
	if err != nil {
		return err
	}
	if err := writePrivate(cfg.TbotConfigPath(), rendered); err != nil {
		return err
	}

	sup := NewSupervisor(o.TbotPath, cfg.TbotConfigPath(), log)
	outputs := make([]string, len(cfg.Targets))
	for i := range cfg.Targets {
		outputs[i] = OutputName(i)
	}
	poller := NewPoller("https://"+cfg.ProxyServer+"/webapi/find", "http://"+cfg.DiagAddr+"/readyz",
		outputs, sup.Status, o.PingClient)
	srv, err := NewServer(cfg, "http://"+o.HTTP.Addr().String(), o.Version, poller.Snapshot)
	if err != nil {
		return err
	}

	// The supervisor and the poller get their own contexts so that they are
	// stopped only after the servers, in this order.
	supCtx, stopSup := context.WithCancel(context.WithoutCancel(ctx))
	defer stopSup()
	supDone := make(chan struct{})
	go func() {
		defer close(supDone)
		sup.Run(supCtx)
	}()

	pollCtx, stopPoll := context.WithCancel(context.WithoutCancel(ctx))
	defer stopPoll()
	pollDone := make(chan struct{})
	go func() {
		defer close(pollDone)
		poller.Run(pollCtx, o.PollInterval)
	}()

	gs := grpc.NewServer()
	srv.Register(gs)
	hs := &http.Server{Handler: srv.Handler(), ReadHeaderTimeout: readHeaderTimeout}
	errc := make(chan error, 2)
	go func() { errc <- gs.Serve(o.GRPC) }()
	go func() { errc <- hs.Serve(o.HTTP) }()
	log.Info("serving", "grpc", o.GRPC.Addr().String(), "http", o.HTTP.Addr().String(), "version", o.Version)

	var runErr error
	select {
	case <-ctx.Done():
	case err := <-errc:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			runErr = fmt.Errorf("serving: %w", err)
		}
	}

	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer cancel()
	if err := hs.Shutdown(shutdownCtx); err != nil {
		_ = hs.Close()
	}
	gs.Stop()
	stopPoll()
	<-pollDone
	stopSup()
	<-supDone
	return runErr
}

// diagAddrFree returns an error if something already accepts TCP connections
// on addr: an orphaned tbot or another driver would answer the poller's
// /readyz in place of this driver's tbot.
func diagAddrFree(addr string) error {
	conn, err := net.DialTimeout("tcp", addr, diagDialTimeout)
	if err != nil {
		return nil
	}
	_ = conn.Close()
	return fmt.Errorf("tbot diagnostics address %s is already in use: another tbot or driver may still be running", addr)
}

// resetOutputDirs removes every output directory of an earlier run, whose
// kubeconfigs may belong to other targets, and creates one empty 0700
// directory per target.
func resetOutputDirs(cfg Config) error {
	if err := os.RemoveAll(cfg.kubeDir()); err != nil {
		return fmt.Errorf("removing old tbot outputs: %w", err)
	}
	for i := range cfg.Targets {
		if err := os.MkdirAll(cfg.OutputDir(i), 0o700); err != nil {
			return fmt.Errorf("creating tbot output directory: %w", err)
		}
	}
	return nil
}

// writePrivate writes data to path with mode 0600, also when path exists.
func writePrivate(path string, data []byte) error {
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return fmt.Errorf("writing %s: %w", path, err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		return fmt.Errorf("writing %s: %w", path, err)
	}
	return nil
}

// LoopbackOnly returns nil if addr's host is a loopback IP address or
// "localhost", and an error otherwise, also for an empty host.
func LoopbackOnly(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("address %q: %w", addr, err)
	}
	if host == "localhost" {
		return nil
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return nil
	}
	return fmt.Errorf("address %q is not a loopback address", addr)
}

// CheckStateDir creates path with mode 0700 if it is missing. An existing
// path must be a directory with no group or other permission bits.
func CheckStateDir(path string) error {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(path, 0o700); err != nil {
			return fmt.Errorf("creating state directory: %w", err)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("state directory: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("state directory %s is not a directory", path)
	}
	if perm := info.Mode().Perm(); perm&0o077 != 0 {
		return fmt.Errorf("state directory %s has mode %04o; it must not be accessible to group or others (want 0700)", path, perm)
	}
	return nil
}
