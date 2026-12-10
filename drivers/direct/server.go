// Package direct is the reference driver: it implements the driver contract by
// proxying straight to Kubernetes APIs it holds credentials for. It is the test
// double for the core and the proof that the contract works.
package direct

import (
	"context"
	"fmt"
	"net/http"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/client-go/rest"

	"github.com/giantswarm/access-prober/drivers/kubeproxy"
	driverv1 "github.com/giantswarm/access-prober/gen/accessprober/driver/v1"
)

const (
	backendKind  = "direct"
	componentKey = "direct"
)

// Target is one Kubernetes API the driver can reach, under the ref the core
// asks for it by.
type Target struct {
	Ref    string
	Config *rest.Config
}

// Server implements the DriverService; the reverse proxy behind the URLs it
// hands out is the shared kubeproxy.
type Server struct {
	driverv1.UnimplementedDriverServiceServer

	version  string
	proxy    *kubeproxy.Proxy
	handlers map[string]http.Handler // by ref
}

var _ driverv1.DriverServiceServer = (*Server)(nil)

// New returns a driver that serves the given targets.
// publicURL is the base URL under which Handler is reachable, e.g. "http://127.0.0.1:9091".
func New(targets []Target, publicURL, version string) (*Server, error) {
	s := &Server{
		version:  version,
		handlers: make(map[string]http.Handler, len(targets)),
	}
	proxy, err := kubeproxy.New(publicURL, func(ref string) (http.Handler, bool) {
		h, ok := s.handlers[ref]
		return h, ok
	})
	if err != nil {
		return nil, err
	}
	s.proxy = proxy
	for _, t := range targets {
		if err := kubeproxy.ValidateRef(t.Ref); err != nil {
			return nil, err
		}
		if t.Config == nil {
			return nil, fmt.Errorf("target %q has no config", t.Ref)
		}
		if _, dup := s.handlers[t.Ref]; dup {
			return nil, fmt.Errorf("duplicate target ref %q", t.Ref)
		}
		h, err := kubeproxy.NewTargetHandler(t.Config)
		if err != nil {
			return nil, fmt.Errorf("target %q: %w", t.Ref, err)
		}
		s.handlers[t.Ref] = h
	}
	return s, nil
}

// Register registers the DriverService on g.
func (s *Server) Register(g *grpc.Server) { driverv1.RegisterDriverServiceServer(g, s) }

// Info describes this driver. It holds no session of its own beyond the
// targets' configs, so it always reports the backend as healthy.
func (s *Server) Info(context.Context, *driverv1.InfoRequest) (*driverv1.InfoResponse, error) {
	return &driverv1.InfoResponse{
		BackendKind:   backendKind,
		DriverVersion: s.version,
		Versions:      []*driverv1.ComponentVersion{{Component: componentKey, Version: s.version}},
		Capabilities:  []driverv1.Capability{driverv1.Capability_CAPABILITY_KUBE},
		BackendStatus: &driverv1.BackendStatus{State: driverv1.BackendState_BACKEND_STATE_HEALTHY},
	}, nil
}

// KubeEndpoint returns the proxy URL for the target with the requested ref,
// path-escaped, and the bearer token the proxy requires. The target's own credentials
// never leave the driver.
func (s *Server) KubeEndpoint(_ context.Context, req *driverv1.KubeEndpointRequest) (*driverv1.KubeEndpointResponse, error) {
	ref := req.GetTargetRef()
	if _, ok := s.handlers[ref]; !ok {
		return nil, status.Errorf(codes.NotFound, "unknown target ref %q", ref)
	}
	endpoint, token := s.proxy.Endpoint(ref)
	return &driverv1.KubeEndpointResponse{Url: endpoint, BearerToken: token}, nil
}

// Handler is the reverse proxy, see kubeproxy.Proxy.Handler.
func (s *Server) Handler() http.Handler { return s.proxy.Handler() }
