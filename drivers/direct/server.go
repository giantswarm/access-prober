// Package direct is the reference driver: it implements the driver contract by
// proxying straight to Kubernetes APIs it holds credentials for. It is the test
// double for the core and the proof that the contract works.
package direct

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"

	driverv1 "github.com/giantswarm/access-prober/gen/accessprober/driver/v1"
)

const (
	backendKind  = "direct"
	targetsPath  = "/targets/"
	componentKey = "direct"
)

// Target is one Kubernetes API the driver can reach, under the ref the core
// asks for it by.
type Target struct {
	Ref    string
	Config *rest.Config
}

// Server implements the DriverService and the reverse proxy behind the URLs
// it hands out.
type Server struct {
	driverv1.UnimplementedDriverServiceServer

	publicURL string
	version   string
	token     string                            // required on every proxied request; never logged
	proxies   map[string]*httputil.ReverseProxy // by ref
}

var _ driverv1.DriverServiceServer = (*Server)(nil)

// New returns a driver that serves the given targets.
// publicURL is the base URL under which Handler is reachable, e.g. "http://127.0.0.1:9091".
func New(targets []Target, publicURL, version string) (*Server, error) {
	if publicURL == "" {
		return nil, errors.New("public URL must not be empty")
	}
	token, err := newToken()
	if err != nil {
		return nil, err
	}
	s := &Server{
		publicURL: strings.TrimRight(publicURL, "/"),
		version:   version,
		token:     token,
		proxies:   make(map[string]*httputil.ReverseProxy, len(targets)),
	}
	for _, t := range targets {
		if t.Ref == "" {
			return nil, errors.New("target ref must not be empty")
		}
		if strings.Contains(t.Ref, "/") {
			return nil, fmt.Errorf("target ref %q must not contain '/'", t.Ref)
		}
		if t.Ref == "." || t.Ref == ".." {
			return nil, fmt.Errorf("target ref %q is not a usable path segment", t.Ref)
		}
		if t.Config == nil {
			return nil, fmt.Errorf("target %q has no config", t.Ref)
		}
		if _, dup := s.proxies[t.Ref]; dup {
			return nil, fmt.Errorf("duplicate target ref %q", t.Ref)
		}
		p, err := newProxy(t.Config)
		if err != nil {
			return nil, fmt.Errorf("target %q: %w", t.Ref, err)
		}
		s.proxies[t.Ref] = p
	}
	return s, nil
}

// newToken returns 32 random bytes, hex-encoded.
func newToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate proxy token: %w", err)
	}
	return hex.EncodeToString(b), nil
}

// authorized reports whether r carries "Authorization: Bearer <token>" with
// the server's token. Only that form is accepted.
func (s *Server) authorized(r *http.Request) bool {
	got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(s.token)) == 1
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
// path-escaped, and the bearer token the proxy requires. The target's own credentials never
// leave the driver.
func (s *Server) KubeEndpoint(_ context.Context, req *driverv1.KubeEndpointRequest) (*driverv1.KubeEndpointResponse, error) {
	ref := req.GetTargetRef()
	if _, ok := s.proxies[ref]; !ok {
		return nil, status.Errorf(codes.NotFound, "unknown target ref %q", ref)
	}
	return &driverv1.KubeEndpointResponse{Url: s.publicURL + targetsPath + url.PathEscape(ref), BearerToken: s.token}, nil
}

// Handler is the reverse proxy: /targets/<ref>/<rest> is forwarded to the
// target's API as /<rest>. The ref is matched in its unescaped form, as it
// appears in the decoded request path. Every request must carry the driver's bearer
// token; this is checked first, so a caller without it cannot tell a known
// ref from an unknown one.
func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.authorized(r) {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "missing or invalid bearer token", http.StatusUnauthorized)
			return
		}
		ref, tail, ok := splitTargetPath(r.URL.Path)
		if !ok {
			http.NotFound(w, r)
			return
		}
		proxy, ok := s.proxies[ref]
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

// splitTargetPath splits "/targets/<ref>/<rest>" into ref and "/<rest>".
// "/targets/<ref>" maps to "/".
func splitTargetPath(p string) (ref, rest string, ok bool) {
	tail, found := strings.CutPrefix(p, targetsPath)
	if !found || tail == "" {
		return "", "", false
	}
	ref, after, hasRest := strings.Cut(tail, "/")
	if ref == "" {
		return "", "", false
	}
	if !hasRest {
		return ref, "/", true
	}
	return ref, "/" + after, true
}
