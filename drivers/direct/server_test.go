package direct_test

import (
	"context"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/client-go/rest"

	"github.com/giantswarm/access-prober/drivers/direct"
	driverv1 "github.com/giantswarm/access-prober/gen/accessprober/driver/v1"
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

// driverToken returns the proxy token srv hands out through KubeEndpoint.
func driverToken(t *testing.T, srv *direct.Server) string {
	t.Helper()
	resp, err := srv.KubeEndpoint(context.Background(), &driverv1.KubeEndpointRequest{TargetRef: "k"})
	if err != nil {
		t.Fatal(err)
	}
	return resp.GetBearerToken()
}

// handlerFor returns the proxy handler for one target "k" at up, and the
// driver token the handler requires.
func handlerFor(t *testing.T, hostSuffix, targetToken string, up *httptest.Server) (http.Handler, string) {
	t.Helper()
	srv, err := direct.New([]direct.Target{{
		Ref:    "k",
		Config: &rest.Config{Host: up.URL + hostSuffix, BearerToken: targetToken},
	}}, "http://driver.invalid", "v")
	if err != nil {
		t.Fatal(err)
	}
	return srv.Handler(), driverToken(t, srv)
}

// withToken sets the driver's bearer token on req and returns it.
func withToken(req *http.Request, token string) *http.Request {
	req.Header.Set("Authorization", "Bearer "+token)
	return req
}

func serve(h http.Handler, req *http.Request) int {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code
}

func TestProxyPreservesMethodBodyAndQuery(t *testing.T) {
	up, got := fakeUpstream(t)
	h, tok := handlerFor(t, "", "", up)
	req := withToken(httptest.NewRequest(http.MethodPost, "/targets/k/api/v1/things?a=1&b=two", strings.NewReader("payload")), tok)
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
	h, tok := handlerFor(t, "", "", up)
	if code := serve(h, withToken(httptest.NewRequest(http.MethodGet, "/targets/k", nil), tok)); code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	if r := got(); len(r) != 1 || r[0].uri != "/" {
		t.Fatalf("got %+v", r)
	}
}

func TestCallerAuthorizationIsReplacedByTargetCredential(t *testing.T) {
	up, got := fakeUpstream(t)
	h, tok := handlerFor(t, "", "target-token", up)
	req := withToken(httptest.NewRequest(http.MethodGet, "/targets/k/version", nil), tok)
	if code := serve(h, req); code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	r := got()
	if len(r) != 1 || r[0].auth != "Bearer target-token" {
		t.Fatalf("got %+v", r)
	}
	if v := r[0].header.Values("Authorization"); len(v) != 1 || strings.Contains(v[0], tok) {
		t.Fatalf("driver token reached the upstream: %q", v)
	}
}

func TestHostPathPrefixIsJoinedAndDotDotRejected(t *testing.T) {
	up, got := fakeUpstream(t)
	h, tok := handlerFor(t, "/k8s/clusters/c-abc", "", up)

	if code := serve(h, withToken(httptest.NewRequest(http.MethodGet, "/targets/k/version", nil), tok)); code != http.StatusOK {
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
		if code := serve(h, withToken(httptest.NewRequest(http.MethodGet, p, nil), tok)); code != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400", p, code)
		}
	}
	if r := got(); len(r) != 1 {
		t.Fatalf("a '..' request reached the upstream: %+v", r)
	}
}

func identityRequest(token string) *http.Request {
	req := withToken(httptest.NewRequest(http.MethodGet, "/targets/k/version", nil), token)
	req.Header.Set("Impersonate-User", "admin")
	req.Header.Set("Impersonate-Group", "system:masters")
	req.Header.Set("Impersonate-Uid", "1234")
	req.Header.Set("Impersonate-Extra-Scopes", "x")
	req.Header.Set("Cookie", "a=b")
	return req
}

func TestCallerIdentityHeadersAreNotForwarded(t *testing.T) {
	up, got := fakeUpstream(t)
	h, tok := handlerFor(t, "", "target-token", up)
	if code := serve(h, identityRequest(tok)); code != http.StatusOK {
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
		Ref: "k",
		Config: &rest.Config{
			Host:        up.URL,
			BearerToken: "target-token",
			Impersonate: rest.ImpersonationConfig{UserName: "narrow-user"},
		},
	}}, "http://driver.invalid", "v")
	if err != nil {
		t.Fatal(err)
	}
	if code := serve(srv.Handler(), identityRequest(driverToken(t, srv))); code != http.StatusOK {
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

func newServer(t *testing.T) *direct.Server {
	t.Helper()
	srv, err := direct.New([]direct.Target{{
		Ref:    "k",
		Config: &rest.Config{Host: "http://127.0.0.1:1"},
	}}, "http://driver.invalid", "v")
	if err != nil {
		t.Fatal(err)
	}
	return srv
}

func TestInfoReportsHealthyBackend(t *testing.T) {
	resp, err := newServer(t).Info(context.Background(), &driverv1.InfoRequest{})
	if err != nil {
		t.Fatal(err)
	}
	st := resp.GetBackendStatus()
	if st.GetState() != driverv1.BackendState_BACKEND_STATE_HEALTHY || st.GetMessage() != "" {
		t.Fatalf("got %v", st)
	}
}

func TestKubeEndpointLooksUpTheRef(t *testing.T) {
	srv := newServer(t)
	resp, err := srv.KubeEndpoint(context.Background(), &driverv1.KubeEndpointRequest{TargetRef: "k"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetUrl() != "http://driver.invalid/targets/k" {
		t.Fatalf("got %q", resp.GetUrl())
	}
	_, err = srv.KubeEndpoint(context.Background(), &driverv1.KubeEndpointRequest{TargetRef: "nope"})
	if status.Code(err) != codes.NotFound {
		t.Fatalf("unknown ref: got %v", err)
	}
}

func TestProxyRequiresTheToken(t *testing.T) {
	up, got := fakeUpstream(t)
	h, tok := handlerFor(t, "", "target-token", up)

	call := func(path, auth string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	for name, tc := range map[string]struct{ path, auth string }{
		"no header":             {"/targets/k/version", ""},
		"wrong token":           {"/targets/k/version", "Bearer wrong"},
		"prefix of the token":   {"/targets/k/version", "Bearer " + tok[:10]},
		"token with extra":      {"/targets/k/version", "Bearer " + tok + "x"},
		"token without scheme":  {"/targets/k/version", tok},
		"basic scheme":          {"/targets/k/version", "Basic " + tok},
		"lowercase scheme":      {"/targets/k/version", "bearer " + tok},
		"unknown ref, no token": {"/targets/nope/version", ""},
		"unknown ref, wrong":    {"/targets/nope/version", "Bearer wrong"},
		"dot-dot, no token":     {"/targets/k/../x", ""},
	} {
		t.Run(name, func(t *testing.T) {
			rec := call(tc.path, tc.auth)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("status %d, want 401", rec.Code)
			}
			if got := rec.Header().Get("WWW-Authenticate"); got != "Bearer" {
				t.Fatalf("WWW-Authenticate = %q, want Bearer", got)
			}
			if strings.Contains(rec.Body.String(), tok) {
				t.Fatalf("response body contains the token: %q", rec.Body.String())
			}
		})
	}
	if r := got(); len(r) != 0 {
		t.Fatalf("an unauthenticated request reached the upstream: %+v", r)
	}

	// With the token the order is: known ref proxied, unknown ref 404, '..' 400.
	if rec := call("/targets/k/version", "Bearer "+tok); rec.Code != http.StatusOK {
		t.Fatalf("with token: status %d", rec.Code)
	}
	r := got()
	if len(r) != 1 || r[0].auth != "Bearer target-token" {
		t.Fatalf("want 1 upstream request with the target's credential, got %+v", r)
	}
	if rec := call("/targets/nope/version", "Bearer "+tok); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown ref with token: status %d, want 404", rec.Code)
	}
	if rec := call("/targets/k/../x", "Bearer "+tok); rec.Code != http.StatusBadRequest {
		t.Fatalf("'..' with token: status %d, want 400", rec.Code)
	}
}

func TestTokensDifferBetweenServers(t *testing.T) {
	a, b := driverToken(t, newServer(t)), driverToken(t, newServer(t))
	if a == b {
		t.Fatalf("two servers share the token %q", a)
	}
	for _, tok := range []string{a, b} {
		if len(tok) != 64 {
			t.Fatalf("token %q has length %d, want 64", tok, len(tok))
		}
		if _, err := hex.DecodeString(tok); err != nil {
			t.Fatalf("token %q is not hex: %v", tok, err)
		}
	}
}

func TestRefsRoundTripThroughTheEndpointURL(t *testing.T) {
	up, got := fakeUpstream(t)
	refs := []string{"node-1.example.com", "a b", "a?b", "a#b", "50%"}
	var targets []direct.Target
	for i, ref := range refs {
		// Each target has its own host path prefix, so the upstream request
		// shows which target it was sent for.
		targets = append(targets, direct.Target{Ref: ref, Config: &rest.Config{Host: fmt.Sprintf("%s/t%d", up.URL, i)}})
	}
	srv, err := direct.New(targets, "http://driver.invalid", "v")
	if err != nil {
		t.Fatal(err)
	}
	h := srv.Handler()
	for i, ref := range refs {
		resp, err := srv.KubeEndpoint(context.Background(), &driverv1.KubeEndpointRequest{TargetRef: ref})
		if err != nil {
			t.Fatalf("ref %q: %v", ref, err)
		}
		req, err := http.NewRequest(http.MethodGet, resp.GetUrl()+"/version", nil)
		if err != nil {
			t.Fatalf("ref %q: url %q: %v", ref, resp.GetUrl(), err)
		}
		if code := serve(h, withToken(req, resp.GetBearerToken())); code != http.StatusOK {
			t.Fatalf("ref %q: url %q: status %d", ref, resp.GetUrl(), code)
		}
		r := got()
		if want := fmt.Sprintf("/t%d/version", i); len(r) != i+1 || r[i].uri != want {
			t.Fatalf("ref %q: url %q: want upstream %q, got %+v", ref, resp.GetUrl(), want, r)
		}
	}
}

func TestNewRejectsDotRefs(t *testing.T) {
	for _, ref := range []string{".", ".."} {
		_, err := direct.New([]direct.Target{{Ref: ref, Config: &rest.Config{Host: "http://127.0.0.1:1"}}}, "http://driver.invalid", "v")
		if err == nil {
			t.Errorf("ref %q: want an error", ref)
		}
	}
}
