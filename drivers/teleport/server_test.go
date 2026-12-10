package teleport

import (
	"context"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"

	driverv1 "github.com/giantswarm/access-prober/gen/accessprober/driver/v1"
)

func serverConfig(t *testing.T) Config {
	t.Helper()
	return Config{
		ProxyServer:     "proxy.example:443",
		JoinMethod:      "bound_keypair",
		JoinToken:       "t",
		StateDir:        t.TempDir(),
		DiagAddr:        "127.0.0.1:3001",
		CredentialTTL:   20 * time.Minute,
		RenewalInterval: 5 * time.Minute,
		Targets:         []string{"alpha", "beta"},
	}
}

func newTestServer(t *testing.T, cfg Config, snap func() Snapshot) *Server {
	t.Helper()
	if snap == nil {
		snap = func() Snapshot { return Snapshot{} }
	}
	s, err := NewServer(cfg, "http://127.0.0.1:9091", "v1.2.3", snap)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// upstream starts a TLS server answering every request with body.
func upstream(t *testing.T, body string) *httptest.Server {
	t.Helper()
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(ts.Close)
	return ts
}

// writeKubeconfig writes a kubeconfig for target i naming ts and its CA.
func writeKubeconfig(t *testing.T, cfg Config, i int, ts *httptest.Server) {
	t.Helper()
	path := cfg.KubeconfigPath(i)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	kc := clientcmdapi.NewConfig()
	kc.Clusters["c"] = &clientcmdapi.Cluster{
		Server:                   ts.URL,
		CertificateAuthorityData: pemOf(ts),
	}
	kc.AuthInfos["u"] = &clientcmdapi.AuthInfo{}
	kc.Contexts["x"] = &clientcmdapi.Context{Cluster: "c", AuthInfo: "u"}
	kc.CurrentContext = "x"
	if err := clientcmd.WriteToFile(*kc, path); err != nil {
		t.Fatal(err)
	}
}

func pemOf(ts *httptest.Server) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ts.Certificate().Raw})
}

// get requests path through the proxy for target ref and returns the body.
func get(t *testing.T, s *Server, ref, path string) string {
	t.Helper()
	resp, err := s.KubeEndpoint(context.Background(), &driverv1.KubeEndpointRequest{TargetRef: ref})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, resp.GetUrl()+path, nil)
	req.Header.Set("Authorization", "Bearer "+resp.GetBearerToken())
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	return rec.Body.String()
}

func TestInfoFromSnapshot(t *testing.T) {
	snap := Snapshot{State: driverv1.BackendState_BACKEND_STATE_REJECTED, Message: "x", ProxyVersion: "18.11.13"}
	s := newTestServer(t, serverConfig(t), func() Snapshot { return snap })

	got, err := s.Info(context.Background(), &driverv1.InfoRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if got.GetBackendKind() != "teleport" || got.GetDriverVersion() != "v1.2.3" {
		t.Errorf("kind/version = %q/%q", got.GetBackendKind(), got.GetDriverVersion())
	}
	if v := got.GetVersions(); len(v) != 1 || v[0].GetComponent() != "proxy" || v[0].GetVersion() != "18.11.13" {
		t.Errorf("versions = %v", v)
	}
	if c := got.GetCapabilities(); len(c) != 1 || c[0] != driverv1.Capability_CAPABILITY_KUBE {
		t.Errorf("capabilities = %v", c)
	}
	if st := got.GetBackendStatus(); st.GetState() != driverv1.BackendState_BACKEND_STATE_REJECTED || st.GetMessage() != "x" {
		t.Errorf("status = %v", st)
	}

	snap = Snapshot{}
	got, err = s.Info(context.Background(), &driverv1.InfoRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.GetVersions()) != 0 {
		t.Errorf("versions = %v, want none", got.GetVersions())
	}
	if got.GetBackendStatus().GetState() != driverv1.BackendState_BACKEND_STATE_UNSPECIFIED {
		t.Errorf("state = %v", got.GetBackendStatus().GetState())
	}
	if c := got.GetCapabilities(); len(c) != 1 || c[0] != driverv1.Capability_CAPABILITY_KUBE {
		t.Errorf("capabilities = %v", c)
	}
}

func TestKubeEndpointReachesTheUpstream(t *testing.T) {
	cfg := serverConfig(t)
	writeKubeconfig(t, cfg, 0, upstream(t, "upstream-a"))
	s := newTestServer(t, cfg, nil)

	if got := get(t, s, "alpha", "/version"); got != "upstream-a" {
		t.Errorf("body = %q", got)
	}
}

func TestUnknownRef(t *testing.T) {
	s := newTestServer(t, serverConfig(t), nil)
	_, err := s.KubeEndpoint(context.Background(), &driverv1.KubeEndpointRequest{TargetRef: "nope"})
	if status.Code(err) != codes.NotFound {
		t.Errorf("code = %v, want NotFound (%v)", status.Code(err), err)
	}
}

func TestMissingKubeconfigIsUnavailable(t *testing.T) {
	cfg := serverConfig(t)
	snap := Snapshot{Targets: map[string]TargetStatus{"kube-0": {Known: true, Reason: "fake: unable to fetch cluster"}}}
	s := newTestServer(t, cfg, func() Snapshot { return snap })

	start := time.Now()
	_, err := s.KubeEndpoint(context.Background(), &driverv1.KubeEndpointRequest{TargetRef: "alpha"})
	if time.Since(start) > time.Second {
		t.Errorf("call took %s", time.Since(start))
	}
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("code = %v, want Unavailable (%v)", status.Code(err), err)
	}
	want := `target "alpha" is not ready: fake: unable to fetch cluster`
	if status.Convert(err).Message() != want {
		t.Errorf("message = %q, want %q", status.Convert(err).Message(), want)
	}

	// No reason from readyz: the fallback text.
	_, err = s.KubeEndpoint(context.Background(), &driverv1.KubeEndpointRequest{TargetRef: "beta"})
	want = `target "beta" is not ready: no kubeconfig yet`
	if status.Code(err) != codes.Unavailable || status.Convert(err).Message() != want {
		t.Errorf("err = %v, want Unavailable %q", err, want)
	}
}

func TestUnloadableKubeconfigIsUnavailable(t *testing.T) {
	cfg := serverConfig(t)
	path := cfg.KubeconfigPath(0)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("not: [a kubeconfig"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := newTestServer(t, cfg, nil)
	_, err := s.KubeEndpoint(context.Background(), &driverv1.KubeEndpointRequest{TargetRef: "alpha"})
	if status.Code(err) != codes.Unavailable {
		t.Errorf("code = %v, want Unavailable (%v)", status.Code(err), err)
	}
}

func TestReplacedKubeconfigIsPickedUp(t *testing.T) {
	cfg := serverConfig(t)
	writeKubeconfig(t, cfg, 0, upstream(t, "upstream-a"))
	s := newTestServer(t, cfg, nil)
	if got := get(t, s, "alpha", "/"); got != "upstream-a" {
		t.Fatalf("first body = %q", got)
	}

	writeKubeconfig(t, cfg, 0, upstream(t, "upstream-b"))
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(cfg.KubeconfigPath(0), later, later); err != nil {
		t.Fatal(err)
	}
	if got := get(t, s, "alpha", "/"); got != "upstream-b" {
		t.Errorf("second body = %q, want upstream-b", got)
	}
}

func TestKubeconfigAppearsLater(t *testing.T) {
	cfg := serverConfig(t)
	s := newTestServer(t, cfg, nil)
	if _, err := s.KubeEndpoint(context.Background(), &driverv1.KubeEndpointRequest{TargetRef: "alpha"}); status.Code(err) != codes.Unavailable {
		t.Fatalf("before: code = %v, want Unavailable", status.Code(err))
	}
	writeKubeconfig(t, cfg, 0, upstream(t, "late"))
	if got := get(t, s, "alpha", "/"); got != "late" {
		t.Errorf("body = %q", got)
	}
}

func TestNewServerRejectsWhatItCannotBuild(t *testing.T) {
	if _, err := NewServer(serverConfig(t), "", "v", func() Snapshot { return Snapshot{} }); err == nil {
		t.Error("empty public URL accepted")
	}
	if _, err := NewServer(Config{}, "http://127.0.0.1:1", "v", func() Snapshot { return Snapshot{} }); err == nil {
		t.Error("invalid config accepted")
	}
}

// writeKubeconfigFile writes data as target i's kubeconfig.
func writeKubeconfigFile(t *testing.T, cfg Config, i int, data []byte) string {
	t.Helper()
	path := cfg.KubeconfigPath(i)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// wantNotLoadable asserts that ref's KubeEndpoint is UNAVAILABLE and names the
// kubeconfig path.
func wantNotLoadable(t *testing.T, s *Server, ref, path string) {
	t.Helper()
	_, err := s.KubeEndpoint(context.Background(), &driverv1.KubeEndpointRequest{TargetRef: ref})
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("code = %v, want Unavailable (%v)", status.Code(err), err)
	}
	prefix := `target "` + ref + `" is not ready: kubeconfig ` + path + ": "
	if msg := status.Convert(err).Message(); !strings.HasPrefix(msg, prefix) {
		t.Errorf("message = %q, want it to start with %q", msg, prefix)
	}
}

func TestEmptyKubeconfigIsUnavailable(t *testing.T) {
	cfg := serverConfig(t)
	path := writeKubeconfigFile(t, cfg, 0, nil)
	wantNotLoadable(t, newTestServer(t, cfg, nil), "alpha", path)
}

func TestEmptyKubeconfigNeverFallsBackToInCluster(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "127.0.0.1")
	t.Setenv("KUBERNETES_SERVICE_PORT", "1")
	cfg := serverConfig(t)
	path := writeKubeconfigFile(t, cfg, 0, nil)
	s := newTestServer(t, cfg, nil)
	if _, ok := s.resolve("alpha"); ok {
		t.Fatal("an empty kubeconfig resolved")
	}
	wantNotLoadable(t, s, "alpha", path)
}

func TestKubeconfigWithoutCurrentContextIsUnavailable(t *testing.T) {
	cfg := serverConfig(t)
	ts := upstream(t, "x")
	kc := clientcmdapi.NewConfig()
	kc.Clusters["c"] = &clientcmdapi.Cluster{Server: ts.URL, CertificateAuthorityData: pemOf(ts)}
	kc.AuthInfos["u"] = &clientcmdapi.AuthInfo{}
	kc.Contexts["x"] = &clientcmdapi.Context{Cluster: "c", AuthInfo: "u"}
	data, err := clientcmd.Write(*kc)
	if err != nil {
		t.Fatal(err)
	}
	path := writeKubeconfigFile(t, cfg, 0, data)
	wantNotLoadable(t, newTestServer(t, cfg, nil), "alpha", path)
}

func TestReadyzReasonWinsOverLoadError(t *testing.T) {
	cfg := serverConfig(t)
	writeKubeconfigFile(t, cfg, 0, nil)
	snap := Snapshot{Targets: map[string]TargetStatus{"kube-0": {Known: true, Reason: "fake: unable to fetch cluster"}}}
	s := newTestServer(t, cfg, func() Snapshot { return snap })
	_, err := s.KubeEndpoint(context.Background(), &driverv1.KubeEndpointRequest{TargetRef: "alpha"})
	want := `target "alpha" is not ready: fake: unable to fetch cluster`
	if status.Code(err) != codes.Unavailable || status.Convert(err).Message() != want {
		t.Errorf("err = %v, want Unavailable %q", err, want)
	}
}

func TestUnchangedKubeconfigIsNotReloaded(t *testing.T) {
	cfg := serverConfig(t)
	writeKubeconfig(t, cfg, 0, upstream(t, "a"))
	s := newTestServer(t, cfg, nil)

	first, ok := s.resolve("alpha")
	if !ok {
		t.Fatal("alpha did not resolve")
	}
	again, ok := s.resolve("alpha")
	if !ok || again != first {
		t.Fatal("an unchanged kubeconfig was loaded again")
	}

	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(cfg.KubeconfigPath(0), later, later); err != nil {
		t.Fatal(err)
	}
	if changed, ok := s.resolve("alpha"); !ok || changed == first {
		t.Fatal("a changed kubeconfig was not loaded again")
	}
}

// Resolving from several goroutines while tbot rewrites the file in place
// (truncate, then write) must be race-free; under -race this is the point.
func TestResolveWhileKubeconfigIsRewritten(t *testing.T) {
	cfg := serverConfig(t)
	servers := []*httptest.Server{upstream(t, "a"), upstream(t, "b")}
	writeKubeconfig(t, cfg, 0, servers[0])
	s := newTestServer(t, cfg, nil)

	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				_, _ = s.resolve("alpha")
				_, _ = s.KubeEndpoint(context.Background(), &driverv1.KubeEndpointRequest{TargetRef: "alpha"})
			}
		}()
	}

	for i := range 50 {
		ts := servers[i%2]
		kc := clientcmdapi.NewConfig()
		kc.Clusters["c"] = &clientcmdapi.Cluster{Server: ts.URL, CertificateAuthorityData: pemOf(ts)}
		kc.AuthInfos["u"] = &clientcmdapi.AuthInfo{}
		kc.Contexts["x"] = &clientcmdapi.Context{Cluster: "c", AuthInfo: "u"}
		kc.CurrentContext = "x"
		if err := clientcmd.WriteToFile(*kc, cfg.KubeconfigPath(0)); err != nil {
			t.Error(err)
			break
		}
		stamp := time.Now().Add(time.Duration(i+1) * time.Second)
		if err := os.Chtimes(cfg.KubeconfigPath(0), stamp, stamp); err != nil {
			t.Error(err)
			break
		}
	}
	close(stop)
	wg.Wait()

	if got := get(t, s, "alpha", "/"); got != "b" {
		t.Errorf("body after the last rewrite = %q, want b", got)
	}
}
