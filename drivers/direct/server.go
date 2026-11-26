// Package direct is the reference driver: it implements the driver contract by
// proxying straight to Kubernetes APIs it holds credentials for. It is the test
// double for the core and the proof that the contract works.
package direct

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httputil"
	"slices"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"

	driverv1 "github.com/giantswarm/access-prober/gen/driver/v1"
)

const (
	backendKind  = "direct"
	targetsPath  = "/targets/"
	componentKey = "direct"
)

// Target is one Kubernetes API the driver can reach.
type Target struct {
	Name   string
	Config *rest.Config
}

// Server implements the Driver service and the reverse proxy behind the URLs
// it hands out.
type Server struct {
	driverv1.UnimplementedDriverServer

	publicURL string
	version   string
	proxies   map[string]*httputil.ReverseProxy
}

var _ driverv1.DriverServer = (*Server)(nil)

// New returns a driver that serves the given targets.
// publicURL is the base URL under which Handler is reachable, e.g. "http://127.0.0.1:9091".
func New(targets []Target, publicURL, version string) (*Server, error) {
	if publicURL == "" {
		return nil, errors.New("public URL must not be empty")
	}
	s := &Server{
		publicURL: strings.TrimRight(publicURL, "/"),
		version:   version,
		proxies:   make(map[string]*httputil.ReverseProxy, len(targets)),
	}
	for _, t := range targets {
		if t.Name == "" {
			return nil, errors.New("target name must not be empty")
		}
		if strings.Contains(t.Name, "/") {
			return nil, fmt.Errorf("target name %q must not contain '/'", t.Name)
		}
		if t.Config == nil {
			return nil, fmt.Errorf("target %q has no config", t.Name)
		}
		if _, dup := s.proxies[t.Name]; dup {
			return nil, fmt.Errorf("duplicate target name %q", t.Name)
		}
		p, err := newProxy(t.Config)
		if err != nil {
			return nil, fmt.Errorf("target %q: %w", t.Name, err)
		}
		s.proxies[t.Name] = p
	}
	return s, nil
}

// newProxy builds a reverse proxy to the API in cfg. The target's credentials
// come from the transport, so they never leave the driver.
func newProxy(cfg *rest.Config) (*httputil.ReverseProxy, error) {
	transport, err := rest.TransportFor(cfg)
	if err != nil {
		return nil, fmt.Errorf("build transport: %w", err)
	}
	base, _, err := rest.DefaultServerURL(cfg.Host, cfg.APIPath, schema.GroupVersion{}, true)
	if err != nil {
		return nil, fmt.Errorf("parse host %q: %w", cfg.Host, err)
	}
	return &httputil.ReverseProxy{
		Transport: transport,
		Rewrite: func(r *httputil.ProxyRequest) {
			out := r.Out
			out.URL.Scheme = base.Scheme
			out.URL.Host = base.Host
			out.Host = base.Host
			out.URL.Path = joinPath(base.Path, out.URL.Path)
			out.URL.RawPath = ""
			// The request reaches the target under the driver's credentials,
			// which the transport adds below. Drop every identity the caller
			// sent: its Authorization and Cookie, and all Impersonate-*
			// headers, so the caller can neither act as someone else nor
			// override the impersonation configured for the target.
			stripCallerIdentity(out.Header)
		},
	}, nil
}

// stripCallerIdentity deletes Authorization, Cookie and every Impersonate-*
// header from h.
func stripCallerIdentity(h http.Header) {
	h.Del("Authorization")
	h.Del("Cookie")
	for name := range h {
		if strings.HasPrefix(http.CanonicalHeaderKey(name), "Impersonate-") {
			delete(h, name)
		}
	}
}

func joinPath(prefix, p string) string {
	return strings.TrimRight(prefix, "/") + p
}

// Register registers the Driver service on g.
func (s *Server) Register(g *grpc.Server) { driverv1.RegisterDriverServer(g, s) }

// Info describes this driver.
func (s *Server) Info(context.Context, *driverv1.InfoRequest) (*driverv1.InfoResponse, error) {
	return &driverv1.InfoResponse{
		BackendKind:   backendKind,
		DriverVersion: s.version,
		Versions:      []*driverv1.ComponentVersion{{Component: componentKey, Version: s.version}},
		Capabilities:  []driverv1.Capability{driverv1.Capability_CAPABILITY_KUBE},
	}, nil
}

// KubeEndpoint returns the proxy URL for a target. It carries no credentials.
func (s *Server) KubeEndpoint(_ context.Context, req *driverv1.KubeEndpointRequest) (*driverv1.KubeEndpointResponse, error) {
	if _, ok := s.proxies[req.GetTarget()]; !ok {
		return nil, status.Errorf(codes.NotFound, "unknown target %q", req.GetTarget())
	}
	return &driverv1.KubeEndpointResponse{Url: s.publicURL + targetsPath + req.GetTarget()}, nil
}

// Handler is the reverse proxy: /targets/<name>/<rest> is forwarded to the
// target's API as /<rest>.
func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name, tail, ok := splitTargetPath(r.URL.Path)
		if !ok {
			http.NotFound(w, r)
			return
		}
		proxy, ok := s.proxies[name]
		if !ok {
			http.NotFound(w, r)
			return
		}
		// r.URL.Path is already percent-decoded, so %2e%2e is caught here too.
		// A ".." would climb out of a target's host path prefix.
		if slices.Contains(strings.Split(tail, "/"), "..") {
			http.Error(w, "path must not contain '..' segments", http.StatusBadRequest)
			return
		}
		r2 := r.Clone(r.Context())
		r2.URL.Path = tail
		r2.URL.RawPath = ""
		proxy.ServeHTTP(w, r2)
	})
}

// splitTargetPath splits "/targets/<name>/<rest>" into name and "/<rest>".
// "/targets/<name>" maps to "/".
func splitTargetPath(p string) (name, rest string, ok bool) {
	tail, found := strings.CutPrefix(p, targetsPath)
	if !found || tail == "" {
		return "", "", false
	}
	name, after, hasRest := strings.Cut(tail, "/")
	if name == "" {
		return "", "", false
	}
	if !hasRest {
		return name, "/", true
	}
	return name, "/" + after, true
}
