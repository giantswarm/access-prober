// Package app wires the prober together: configuration, driver clients, the
// check registry, the runner, and the HTTP endpoints.
package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/giantswarm/access-prober/internal/check"
	"github.com/giantswarm/access-prober/internal/check/kubeapi"
	"github.com/giantswarm/access-prober/internal/config"
	"github.com/giantswarm/access-prober/internal/driver"
	"github.com/giantswarm/access-prober/internal/metrics"
	"github.com/giantswarm/access-prober/internal/probe"
	"github.com/giantswarm/access-prober/internal/runner"
)

const shutdownTimeout = 5 * time.Second

// Run dials every driver in cfg, registers the checks, starts the runner and serves
// /metrics and /healthz on cfg.ListenAddress. It returns when ctx is done.
// ready, if not nil, receives the bound listen address once the HTTP server is up.
func Run(ctx context.Context, cfg config.Config, log *slog.Logger, ready chan<- string) error {
	backends := make(map[string]runner.Backend, len(cfg.Backends))
	defer func() {
		for _, b := range backends {
			if c, ok := b.(*driver.Client); ok {
				_ = c.Close()
			}
		}
	}()
	for _, b := range cfg.Backends {
		c, err := driver.Dial(b.Name, b.Driver.Address)
		if err != nil {
			return fmt.Errorf("dialling driver for backend %q: %w", b.Name, err)
		}
		backends[b.Name] = c
	}

	checks := check.NewRegistry()
	checks.Register(kubeapi.New())
	probes := probe.Expand(cfg, checks.All())
	logProbeSummary(log, cfg, probes)

	reg := prometheus.NewRegistry()
	sink := metrics.New(reg)

	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.HandlerFor(reg, promhttp.HandlerOpts{}))
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	lis, err := net.Listen("tcp", cfg.ListenAddress)
	if err != nil {
		return fmt.Errorf("listening on %q: %w", cfg.ListenAddress, err)
	}
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.Serve(lis) }()
	log.Info("serving", "address", lis.Addr().String())
	if ready != nil {
		// Never let a reader that is not there hold up the prober.
		addr := lis.Addr().String()
		go func() {
			select {
			case ready <- addr:
			case <-ctx.Done():
			}
		}()
	}

	r := &runner.Runner{
		Instance: cfg.Instance,
		Interval: cfg.Interval,
		Timeout:  cfg.Timeout,
		Backends: backends,
		Probes:   probes,
		Sink:     sink,
		Log:      log,
	}
	runErr := r.Run(ctx)

	// Run returns at once on a wiring error, and only after ctx is done otherwise.
	// Wait for ctx so a clean shutdown means ctx is done; a wiring error returns now.
	if runErr == nil {
		select {
		case <-ctx.Done():
		case err := <-serveErr:
			if !errors.Is(err, http.ErrServerClosed) {
				runErr = fmt.Errorf("serving http: %w", err)
			}
		}
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil && runErr == nil {
		runErr = fmt.Errorf("shutting down http server: %w", err)
	}
	return runErr
}

// logProbeSummary logs how many backends, targets and probes there are, and
// warns about every target that no registered check applies to.
func logProbeSummary(log *slog.Logger, cfg config.Config, probes []probe.Probe) {
	withProbes := map[[2]string]bool{}
	for _, p := range probes {
		withProbes[[2]string{p.Backend, p.Target.Name}] = true
	}
	targets := 0
	for _, b := range cfg.Backends {
		for _, t := range b.Targets {
			targets++
			if !withProbes[[2]string{b.Name, t.Name}] {
				log.Warn("target has no probes: no check applies to its kind", "backend", b.Name, "target", t.Name, "kind", t.Kind)
			}
		}
	}
	log.Info("probes expanded", "backends", len(cfg.Backends), "targets", targets, "probes", len(probes))
}
