// Package kubeproxy is the reverse proxy shared by the drivers. It serves
// /targets/<ref>/<rest> behind a random bearer token and forwards each request
// to the handler a Resolver returns for the ref.
package kubeproxy

import (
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

	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
)

const targetsPath = "/targets/"

// Resolver returns the handler for a target ref. It is called on every request.
type Resolver func(ref string) (http.Handler, bool)

// Proxy is the token-guarded front of a set of targets.
type Proxy struct {
	publicURL string
	token     string // required on every proxied request; never logged
	resolve   Resolver
}

// New returns a Proxy. publicURL is the base URL under which Handler is
// reachable, e.g. "http://127.0.0.1:9091".
func New(publicURL string, resolve Resolver) (*Proxy, error) {
	if publicURL == "" {
		return nil, errors.New("public URL must not be empty")
	}
	if resolve == nil {
		return nil, errors.New("resolver must not be nil")
	}
	token, err := newToken()
	if err != nil {
		return nil, err
	}
	return &Proxy{
		publicURL: strings.TrimRight(publicURL, "/"),
		token:     token,
		resolve:   resolve,
	}, nil
}

// ValidateRef reports whether ref can serve as one path segment of the proxy URL.
func ValidateRef(ref string) error {
	if ref == "" {
		return errors.New("target ref must not be empty")
	}
	if strings.Contains(ref, "/") {
		return fmt.Errorf("target ref %q must not contain '/'", ref)
	}
	if ref == "." || ref == ".." {
		return fmt.Errorf("target ref %q is not a usable path segment", ref)
	}
	return nil
}

// Endpoint returns the proxy URL for ref, path-escaped, and the bearer token
// the proxy requires.
func (p *Proxy) Endpoint(ref string) (endpointURL, token string) {
	return p.publicURL + targetsPath + url.PathEscape(ref), p.token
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
// the proxy's token. Only that form is accepted.
func (p *Proxy) authorized(r *http.Request) bool {
	got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(p.token)) == 1
}

// Handler is the reverse proxy: /targets/<ref>/<rest> is forwarded to the
// ref's handler as /<rest>. The ref is matched in its unescaped form, as it
// appears in the decoded request path. Every request must carry the bearer
// token; this is checked first, so a caller without it cannot tell a known
// ref from an unknown one.
func (p *Proxy) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !p.authorized(r) {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "missing or invalid bearer token", http.StatusUnauthorized)
			return
		}
		ref, tail, ok := splitTargetPath(r.URL.Path)
		if !ok {
			http.NotFound(w, r)
			return
		}
		target, ok := p.resolve(ref)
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
		target.ServeHTTP(w, r2)
	})
}

// NewTargetHandler builds a reverse proxy to the API in cfg. The target's
// credentials come from the transport, so they never leave the driver.
func NewTargetHandler(cfg *rest.Config) (http.Handler, error) {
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
