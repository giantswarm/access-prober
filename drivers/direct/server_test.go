package direct_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"k8s.io/client-go/rest"

	"github.com/giantswarm/access-prober/drivers/direct"
)

type received struct {
	method, uri, auth, body string
	header                  http.Header
}

// fakeUpstream records every request it gets.
func fakeUpstream(t *testing.T) (*httptest.Server, func() []received) {
	t.Helper()
	var mu sync.Mutex
	var got []received
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		got = append(got, received{r.Method, r.URL.RequestURI(), r.Header.Get("Authorization"), string(b), r.Header.Clone()})
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(ts.Close)
	return ts, func() []received {
		mu.Lock()
		defer mu.Unlock()
		return append([]received(nil), got...)
	}
}

func handlerFor(t *testing.T, hostSuffix, token string, up *httptest.Server) http.Handler {
	t.Helper()
	srv, err := direct.New([]direct.Target{{
		Name:   "k",
		Config: &rest.Config{Host: up.URL + hostSuffix, BearerToken: token},
	}}, "http://driver.invalid", "v")
	if err != nil {
		t.Fatal(err)
	}
	return srv.Handler()
}

func serve(h http.Handler, req *http.Request) int {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code
}

func TestProxyPreservesMethodBodyAndQuery(t *testing.T) {
	up, got := fakeUpstream(t)
	h := handlerFor(t, "", "", up)
	req := httptest.NewRequest(http.MethodPost, "/targets/k/api/v1/things?a=1&b=two", strings.NewReader("payload"))
	if code := serve(h, req); code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	r := got()
	if len(r) != 1 || r[0].method != http.MethodPost || r[0].uri != "/api/v1/things?a=1&b=two" || r[0].body != "payload" {
		t.Fatalf("got %+v", r)
	}
}

func TestBareTargetPathMapsToRoot(t *testing.T) {
	up, got := fakeUpstream(t)
	h := handlerFor(t, "", "", up)
	if code := serve(h, httptest.NewRequest(http.MethodGet, "/targets/k", nil)); code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	if r := got(); len(r) != 1 || r[0].uri != "/" {
		t.Fatalf("got %+v", r)
	}
}

func TestCallerAuthorizationIsReplacedByTargetCredential(t *testing.T) {
	up, got := fakeUpstream(t)
	h := handlerFor(t, "", "target-token", up)
	req := httptest.NewRequest(http.MethodGet, "/targets/k/version", nil)
	req.Header.Set("Authorization", "Bearer bogus")
	if code := serve(h, req); code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	if r := got(); len(r) != 1 || r[0].auth != "Bearer target-token" {
		t.Fatalf("got %+v", r)
	}
}

func TestHostPathPrefixIsJoinedAndDotDotRejected(t *testing.T) {
	up, got := fakeUpstream(t)
	h := handlerFor(t, "/k8s/clusters/c-abc", "", up)

	if code := serve(h, httptest.NewRequest(http.MethodGet, "/targets/k/version", nil)); code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	if r := got(); len(r) != 1 || r[0].uri != "/k8s/clusters/c-abc/version" {
		t.Fatalf("prefix not joined: %+v", r)
	}

	for _, p := range []string{
		"/targets/k/../../other",
		"/targets/k/%2e%2e/%2E%2e/other",
		"/targets/k/a/../../../other",
	} {
		if code := serve(h, httptest.NewRequest(http.MethodGet, p, nil)); code != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400", p, code)
		}
	}
	if r := got(); len(r) != 1 {
		t.Fatalf("a '..' request reached the upstream: %+v", r)
	}
}

func identityRequest() *http.Request {
	req := httptest.NewRequest(http.MethodGet, "/targets/k/version", nil)
	req.Header.Set("Impersonate-User", "admin")
	req.Header.Set("Impersonate-Group", "system:masters")
	req.Header.Set("Impersonate-Uid", "1234")
	req.Header.Set("Impersonate-Extra-Scopes", "x")
	req.Header.Set("Cookie", "a=b")
	return req
}

func TestCallerIdentityHeadersAreNotForwarded(t *testing.T) {
	up, got := fakeUpstream(t)
	h := handlerFor(t, "", "target-token", up)
	if code := serve(h, identityRequest()); code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	r := got()
	if len(r) != 1 {
		t.Fatalf("got %+v", r)
	}
	for name := range r[0].header {
		if strings.HasPrefix(name, "Impersonate-") || name == "Cookie" {
			t.Errorf("header %s reached the upstream: %q", name, r[0].header.Values(name))
		}
	}
}

func TestTargetImpersonationWinsOverCaller(t *testing.T) {
	up, got := fakeUpstream(t)
	srv, err := direct.New([]direct.Target{{
		Name: "k",
		Config: &rest.Config{
			Host:        up.URL,
			BearerToken: "target-token",
			Impersonate: rest.ImpersonationConfig{UserName: "narrow-user"},
		},
	}}, "http://driver.invalid", "v")
	if err != nil {
		t.Fatal(err)
	}
	if code := serve(srv.Handler(), identityRequest()); code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	r := got()
	if len(r) != 1 {
		t.Fatalf("got %+v", r)
	}
	if u := r[0].header.Values("Impersonate-User"); len(u) != 1 || u[0] != "narrow-user" {
		t.Fatalf("Impersonate-User upstream = %q, want [narrow-user]", u)
	}
	for _, name := range []string{"Impersonate-Group", "Impersonate-Uid", "Impersonate-Extra-Scopes", "Cookie"} {
		if v := r[0].header.Values(name); len(v) != 0 {
			t.Errorf("header %s reached the upstream: %q", name, v)
		}
	}
}
