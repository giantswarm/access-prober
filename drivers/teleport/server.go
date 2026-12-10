package teleport

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/giantswarm/access-prober/drivers/kubeproxy"
	driverv1 "github.com/giantswarm/access-prober/gen/accessprober/driver/v1"
)

const (
	backendKind  = "teleport"
	componentKey = "proxy"

	noKubeconfigReason = "no kubeconfig yet"
)

// cachedHandler is the handler built from one version of a kubeconfig file.
type cachedHandler struct {
	modTime time.Time
	size    int64
	handler http.Handler
}

// Server implements the DriverService on top of the kubeconfigs tbot writes;
// the reverse proxy behind the URLs it hands out is the shared kubeproxy.
type Server struct {
	driverv1.UnimplementedDriverServiceServer

	cfg      Config
	version  string
	snapshot func() Snapshot
	proxy    *kubeproxy.Proxy
	index    map[string]int // target ref -> index in cfg.Targets

	mu       sync.Mutex
	handlers map[string]cachedHandler // by ref
}

var _ driverv1.DriverServiceServer = (*Server)(nil)

// NewServer returns a driver server for cfg's targets. publicURL is the base
// URL under which Handler is reachable, e.g. "http://127.0.0.1:9091". It
// reads nothing from disk and starts nothing.
func NewServer(cfg Config, publicURL, version string, snapshot func() Snapshot) (*Server, error) {
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid teleport config: %w", err)
	}
	s := &Server{
		cfg:      cfg,
		version:  version,
		snapshot: snapshot,
		index:    make(map[string]int, len(cfg.Targets)),
		handlers: make(map[string]cachedHandler, len(cfg.Targets)),
	}
	for i, t := range cfg.Targets {
		s.index[t] = i
	}
	proxy, err := kubeproxy.New(publicURL, s.resolve)
	if err != nil {
		return nil, err
	}
	s.proxy = proxy
	return s, nil
}

// Register registers the DriverService on g.
func (s *Server) Register(g *grpc.Server) { driverv1.RegisterDriverServiceServer(g, s) }

// Handler is the reverse proxy, see kubeproxy.Proxy.Handler.
func (s *Server) Handler() http.Handler { return s.proxy.Handler() }

// Info describes this driver from the latest snapshot. It does no I/O.
func (s *Server) Info(context.Context, *driverv1.InfoRequest) (*driverv1.InfoResponse, error) {
	snap := s.snapshot()
	resp := &driverv1.InfoResponse{
		BackendKind:   backendKind,
		DriverVersion: s.version,
		Capabilities:  []driverv1.Capability{driverv1.Capability_CAPABILITY_KUBE},
		BackendStatus: &driverv1.BackendStatus{State: snap.State, Message: snap.Message},
	}
	if snap.ProxyVersion != "" {
		resp.Versions = []*driverv1.ComponentVersion{{Component: componentKey, Version: snap.ProxyVersion}}
	}
	return resp, nil
}

// KubeEndpoint returns the proxy URL and token for a configured target whose
// kubeconfig is present and loads. Any other state is answered at once.
func (s *Server) KubeEndpoint(_ context.Context, req *driverv1.KubeEndpointRequest) (*driverv1.KubeEndpointResponse, error) {
	ref := req.GetTargetRef()
	i, ok := s.index[ref]
	if !ok {
		return nil, status.Errorf(codes.NotFound, "unknown target ref %q", ref)
	}
	if _, err := s.load(ref); err != nil {
		reason := s.snapshot().Targets[OutputName(i)].Reason
		if reason == "" {
			reason = noKubeconfigReason
			if !errors.Is(err, os.ErrNotExist) {
				reason = fmt.Sprintf("kubeconfig %s: %v", s.cfg.KubeconfigPath(i), err)
			}
		}
		return nil, status.Errorf(codes.Unavailable, "target %q is not ready: %s", ref, reason)
	}
	endpoint, token := s.proxy.Endpoint(ref)
	return &driverv1.KubeEndpointResponse{Url: endpoint, BearerToken: token}, nil
}

// resolve is the kubeproxy.Resolver: the handler for ref, if it has one.
func (s *Server) resolve(ref string) (http.Handler, bool) {
	h, err := s.load(ref)
	return h, err == nil
}

// load returns the handler for ref, rebuilding it when the target's
// kubeconfig changed on disk. A file that is missing or does not load is an
// error (os.ErrNotExist for a missing one) and is tried again on the next
// call. The error never carries the file's content.
func (s *Server) load(ref string) (http.Handler, error) {
	i, ok := s.index[ref]
	if !ok {
		return nil, fmt.Errorf("unknown target ref %q", ref)
	}
	path := s.cfg.KubeconfigPath(i)
	// Stat before loading: a change during the load is seen on the next call.
	info, err := os.Stat(path)
	if err != nil {
		s.drop(ref)
		return nil, err
	}

	s.mu.Lock()
	c, cached := s.handlers[ref]
	s.mu.Unlock()
	if cached && c.modTime.Equal(info.ModTime()) && c.size == info.Size() {
		return c.handler, nil
	}

	h, err := loadHandler(path)
	if err != nil {
		s.drop(ref)
		return nil, err
	}

	s.mu.Lock()
	s.handlers[ref] = cachedHandler{modTime: info.ModTime(), size: info.Size(), handler: h}
	s.mu.Unlock()
	return h, nil
}

// loadHandler builds the target handler from the kubeconfig at path, from that
// file alone. tbot rewrites the file in place, so a load can see it empty; an
// empty or incomplete file is an error and never falls back to in-cluster or
// any other credentials.
func loadHandler(path string) (http.Handler, error) {
	cfg, err := clientcmd.LoadFromFile(path)
	if err != nil {
		return nil, err
	}
	switch {
	case len(cfg.Clusters) == 0:
		return nil, errors.New("no clusters")
	case len(cfg.Contexts) == 0:
		return nil, errors.New("no contexts")
	case cfg.CurrentContext == "":
		return nil, errors.New("no current context")
	}
	restCfg, err := clientcmd.NewNonInteractiveClientConfig(*cfg, cfg.CurrentContext, &clientcmd.ConfigOverrides{}, nil).ClientConfig()
	if err != nil {
		return nil, err
	}
	return kubeproxy.NewTargetHandler(restCfg)
}

func (s *Server) drop(ref string) {
	s.mu.Lock()
	delete(s.handlers, ref)
	s.mu.Unlock()
}
