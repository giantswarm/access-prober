// Command driver-teleport is the Teleport driver. It runs tbot as a child
// process, serves the driver contract over gRPC and proxies target Kubernetes
// APIs over HTTP through the kubeconfigs tbot writes. It listens on loopback
// only.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"github.com/giantswarm/access-prober/drivers/teleport"
)

// version is overridden at build time with -ldflags -X. Without it the driver
// reads the version Go stamps into the binary (see driverVersion).
var version = "dev"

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
	grpcAddr := flag.String("grpc-address", "127.0.0.1:9090", "address of the gRPC listener (loopback only)")
	httpAddr := flag.String("http-address", "127.0.0.1:9091", "address of the HTTP proxy listener (loopback only)")
	diagAddr := flag.String("tbot-diag-address", "127.0.0.1:9092", "address of tbot's diagnostics listener (loopback only)")
	proxyServer := flag.String("proxy-server", "", "host:port of the Teleport proxy (required)")
	joinMethod := flag.String("join-method", "bound_keypair", "tbot join method: bound_keypair or kubernetes")
	joinToken := flag.String("join-token", "", "name of the tbot join token (required)")
	stateDir := flag.String("state-dir", "", "absolute path of the driver's state directory, mode 0700 (required)")
	tbotPath := flag.String("tbot-path", "tbot", "path of the tbot binary")
	credentialTTL := flag.Duration("credential-ttl", 20*time.Minute, "TTL of the credentials tbot requests")
	renewalInterval := flag.Duration("renewal-interval", 5*time.Minute, "how often tbot renews its credentials")
	var targets targetFlags
	flag.Var(&targets, "target", "Teleport Kubernetes cluster name (repeatable, at least one); it is what the prober config's target ref names")
	flag.Parse()

	var missing []string
	if *proxyServer == "" {
		missing = append(missing, "--proxy-server")
	}
	if *joinToken == "" {
		missing = append(missing, "--join-token")
	}
	if *stateDir == "" {
		missing = append(missing, "--state-dir")
	}
	if len(targets) == 0 {
		missing = append(missing, "--target")
	}
	if len(missing) > 0 {
		flag.Usage()
		return fmt.Errorf("missing required flags: %s", strings.Join(missing, ", "))
	}

	// Refuse a non-loopback address before binding it; Run checks again.
	for _, addr := range []string{*grpcAddr, *httpAddr} {
		if err := teleport.LoopbackOnly(addr); err != nil {
			return err
		}
	}

	grpcLis, err := net.Listen("tcp", *grpcAddr)
	if err != nil {
		return fmt.Errorf("listening on %q: %w", *grpcAddr, err)
	}
	defer func() { _ = grpcLis.Close() }()
	httpLis, err := net.Listen("tcp", *httpAddr)
	if err != nil {
		return fmt.Errorf("listening on %q: %w", *httpAddr, err)
	}
	defer func() { _ = httpLis.Close() }()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()

	info, ok := debug.ReadBuildInfo()

	return teleport.Run(ctx, teleport.Options{
		Config: teleport.Config{
			ProxyServer:     *proxyServer,
			JoinMethod:      *joinMethod,
			JoinToken:       *joinToken,
			StateDir:        *stateDir,
			DiagAddr:        *diagAddr,
			CredentialTTL:   *credentialTTL,
			RenewalInterval: *renewalInterval,
			Targets:         targets,
		},
		TbotPath: *tbotPath,
		Version:  driverVersion(version, info, ok),
		GRPC:     grpcLis,
		HTTP:     httpLis,
		Log:      log,
	})
}
