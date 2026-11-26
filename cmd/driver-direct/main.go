// Command driver-direct is the reference driver. It serves the driver contract
// over gRPC and proxies target Kubernetes APIs over HTTP.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"google.golang.org/grpc"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/giantswarm/access-prober/drivers/direct"
)

// version is overridden at build time with -ldflags -X.
var version = "dev"

const inCluster = "in-cluster"

type targetFlags []string

func (t *targetFlags) String() string     { return strings.Join(*t, ",") }
func (t *targetFlags) Set(v string) error { *t = append(*t, v); return nil }

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	if err := run(log); err != nil {
		log.Error("driver failed", "error", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	grpcAddr := flag.String("grpc-address", "127.0.0.1:9090", "address of the gRPC listener")
	httpAddr := flag.String("http-address", "127.0.0.1:9091", "address of the HTTP proxy listener")
	var specs targetFlags
	flag.Var(&specs, "target", "target as ref=kubeconfig-path, or ref=in-cluster (repeatable); ref is what the prober config's target ref names")
	flag.Parse()

	if len(specs) == 0 {
		flag.Usage()
		return errors.New("at least one --target is required")
	}
	targets, err := loadTargets(specs)
	if err != nil {
		return err
	}

	srv, err := direct.New(targets, "http://"+*httpAddr, version)
	if err != nil {
		return err
	}

	grpcLis, err := net.Listen("tcp", *grpcAddr)
	if err != nil {
		return fmt.Errorf("listening on %q: %w", *grpcAddr, err)
	}
	httpLis, err := net.Listen("tcp", *httpAddr)
	if err != nil {
		_ = grpcLis.Close()
		return fmt.Errorf("listening on %q: %w", *httpAddr, err)
	}

	gs := grpc.NewServer()
	srv.Register(gs)
	hs := &http.Server{Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second}

	errc := make(chan error, 2)
	go func() { errc <- gs.Serve(grpcLis) }()
	go func() { errc <- hs.Serve(httpLis) }()
	log.Info("serving", "grpc", grpcLis.Addr().String(), "http", httpLis.Addr().String(), "version", version)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var runErr error
	select {
	case <-ctx.Done():
	case err := <-errc:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			runErr = fmt.Errorf("serving: %w", err)
		}
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = hs.Shutdown(shutdownCtx)
	gs.Stop()
	return runErr
}

func loadTargets(specs []string) ([]direct.Target, error) {
	targets := make([]direct.Target, 0, len(specs))
	for _, s := range specs {
		ref, path, ok := strings.Cut(s, "=")
		if !ok || ref == "" || path == "" {
			return nil, fmt.Errorf("invalid --target %q: want ref=path", s)
		}
		var cfg *rest.Config
		var err error
		if path == inCluster {
			cfg, err = rest.InClusterConfig()
		} else {
			cfg, err = clientcmd.BuildConfigFromFlags("", path)
		}
		if err != nil {
			return nil, fmt.Errorf("target %q: %w", ref, err)
		}
		targets = append(targets, direct.Target{Ref: ref, Config: cfg})
	}
	return targets, nil
}
