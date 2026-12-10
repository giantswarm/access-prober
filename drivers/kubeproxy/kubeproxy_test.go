package kubeproxy_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"k8s.io/client-go/rest"

	"github.com/giantswarm/access-prober/drivers/kubeproxy"
)

func TestResolverIsCalledPerRequest(t *testing.T) {
	var ready atomic.Bool
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("up")) })
	p, err := kubeproxy.New("http://127.0.0.1:1", func(ref string) (http.Handler, bool) {
		return ok, ref == "k.example.com" && ready.Load()
	})
	if err != nil {
		t.Fatal(err)
	}
	endpoint, token := p.Endpoint("k.example.com")

	get := func(withToken bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, endpoint+"/version", nil)
		if withToken {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		p.Handler().ServeHTTP(rec, req)
		return rec
	}

	if rec := get(true); rec.Code != http.StatusNotFound {
		t.Fatalf("before ready: got %d, want 404", rec.Code)
	}
	if rec := get(false); rec.Code != http.StatusUnauthorized {
		t.Fatalf("before ready, no token: got %d, want 401", rec.Code)
	}

	ready.Store(true)

	rec := get(true)
	if rec.Code != http.StatusOK || rec.Body.String() != "up" {
		t.Fatalf("after ready: got %d %q, want 200 \"up\"", rec.Code, rec.Body.String())
	}
	if rec := get(false); rec.Code != http.StatusUnauthorized {
		t.Fatalf("after ready, no token: got %d, want 401", rec.Code)
	}
}

func TestNewRejectsNilResolver(t *testing.T) {
	if _, err := kubeproxy.New("http://127.0.0.1:1", nil); err == nil {
		t.Fatal("New accepted a nil resolver")
	}
}

func TestValidateRef(t *testing.T) {
	for _, ref := range []string{"", "a/b", ".", ".."} {
		if err := kubeproxy.ValidateRef(ref); err == nil {
			t.Errorf("ValidateRef(%q) = nil, want an error", ref)
		}
	}
	for _, ref := range []string{"k.example.com", "a..b", "..x"} {
		if err := kubeproxy.ValidateRef(ref); err != nil {
			t.Errorf("ValidateRef(%q) = %v, want nil", ref, err)
		}
	}
}

func TestDotDotSegmentIsRejected(t *testing.T) {
	reached := false
	target := http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true })
	p, err := kubeproxy.New("http://127.0.0.1:1", func(string) (http.Handler, bool) { return target, true })
	if err != nil {
		t.Fatal(err)
	}
	endpoint, token := p.Endpoint("k")
	for _, path := range []string{"/api/../secrets", "/api/%2e%2e/secrets", "/..", "/%2E%2E"} {
		req := httptest.NewRequest(http.MethodGet, endpoint+path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		p.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: got %d, want 400", path, rec.Code)
		}
	}
	if reached {
		t.Error("a request with a '..' segment reached the target")
	}
}

func TestCallerIdentityDoesNotReachTheTarget(t *testing.T) {
	got := make(chan http.Header, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		got <- r.Header.Clone()
	}))
	t.Cleanup(upstream.Close)

	h, err := kubeproxy.NewTargetHandler(&rest.Config{Host: upstream.URL})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "/version", nil)
	req.Header.Set("Authorization", "Bearer caller")
	req.Header.Set("Cookie", "session=caller")
	req.Header.Set("Impersonate-User", "admin")
	req.Header.Add("Impersonate-Group", "system:masters")
	req.Header.Set("Impersonate-Uid", "1")
	req.Header.Set("Impersonate-Extra-Scopes", "all")
	req.Header.Set("X-Kept", "yes")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}

	hdr := <-got
	if hdr.Get("X-Kept") != "yes" {
		t.Errorf("X-Kept = %q, want it forwarded", hdr.Get("X-Kept"))
	}
	for name := range hdr {
		if name == "Authorization" || name == "Cookie" || strings.HasPrefix(name, "Impersonate-") {
			t.Errorf("header %s reached the target: %q", name, hdr.Values(name))
		}
	}
}
