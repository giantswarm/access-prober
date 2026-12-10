package driver

import (
	"context"
	"net"
	"slices"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"

	driverv1 "github.com/giantswarm/access-prober/gen/accessprober/driver/v1"
	"github.com/giantswarm/access-prober/internal/check"
)

type fakeDriver struct {
	driverv1.UnimplementedDriverServiceServer
	info     *driverv1.InfoResponse
	endpoint *driverv1.KubeEndpointResponse
	lastRef  string
	calls    int
}

func (f *fakeDriver) Info(context.Context, *driverv1.InfoRequest) (*driverv1.InfoResponse, error) {
	return f.info, nil
}

func (f *fakeDriver) KubeEndpoint(_ context.Context, req *driverv1.KubeEndpointRequest) (*driverv1.KubeEndpointResponse, error) {
	f.calls++
	f.lastRef = req.GetTargetRef()
	return f.endpoint, nil
}

func startFake(t *testing.T, fake *fakeDriver) *Client {
	t.Helper()
	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer()
	driverv1.RegisterDriverServiceServer(srv, fake)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	c, err := dialWith("fake",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func TestInfoMapsVersionsAndCapabilities(t *testing.T) {
	c := startFake(t, &fakeDriver{info: &driverv1.InfoResponse{
		BackendKind:   "direct",
		DriverVersion: "0.1.0",
		Versions:      []*driverv1.ComponentVersion{{Component: "auth", Version: "18.11.13"}},
		Capabilities: []driverv1.Capability{
			driverv1.Capability_CAPABILITY_KUBE,
			driverv1.Capability(99),
		},
	}})
	info, err := c.Info(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if info.BackendKind != "direct" || !slices.Equal(info.Versions, []check.ComponentVersion{{Component: "auth", Version: "18.11.13"}}) {
		t.Fatalf("got %+v", info)
	}
	if !info.Supports(check.CapabilityKube) {
		t.Fatal("kube not supported")
	}
	if info.Supports(check.CapabilityKube, check.CapabilityNode) {
		t.Fatal("node reported as supported")
	}
	if len(info.Capabilities) != 1 {
		t.Fatalf("unknown capability not ignored: %+v", info.Capabilities)
	}
}

func TestInfoKeepsSeveralVersionsOfOneComponent(t *testing.T) {
	c := startFake(t, &fakeDriver{info: &driverv1.InfoResponse{
		Versions: []*driverv1.ComponentVersion{
			{Component: "proxy", Version: "18.12.0"},
			{Component: "auth", Version: "18.12.0"},
			{Component: "proxy", Version: "18.11.13"},
			{Component: "proxy", Version: "18.12.0"}, // exact duplicate
		},
	}})
	info, err := c.Info(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []check.ComponentVersion{
		{Component: "auth", Version: "18.12.0"},
		{Component: "proxy", Version: "18.11.13"},
		{Component: "proxy", Version: "18.12.0"},
	}
	if !slices.Equal(info.Versions, want) {
		t.Fatalf("got %v", info.Versions)
	}
}

func TestInfoMapsBackendState(t *testing.T) {
	for _, tc := range []struct {
		in   *driverv1.BackendStatus
		want check.BackendState
	}{
		{nil, check.BackendUnknown},
		{&driverv1.BackendStatus{}, check.BackendUnknown},
		{&driverv1.BackendStatus{State: driverv1.BackendState_BACKEND_STATE_HEALTHY}, check.BackendHealthy},
		{&driverv1.BackendStatus{State: driverv1.BackendState_BACKEND_STATE_UNREACHABLE}, check.BackendUnreachable},
		{&driverv1.BackendStatus{State: driverv1.BackendState_BACKEND_STATE_REJECTED, Message: "x509"}, check.BackendRejected},
		{&driverv1.BackendStatus{State: driverv1.BackendState(99)}, check.BackendUnknown},
	} {
		c := startFake(t, &fakeDriver{info: &driverv1.InfoResponse{BackendStatus: tc.in}})
		info, err := c.Info(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if info.State != tc.want {
			t.Errorf("%v: got %q, want %q", tc.in, info.State, tc.want)
		}
	}
}

func TestInfoCarriesStateMessage(t *testing.T) {
	c := startFake(t, &fakeDriver{info: &driverv1.InfoResponse{BackendStatus: &driverv1.BackendStatus{
		State: driverv1.BackendState_BACKEND_STATE_REJECTED, Message: "x509: certificate expired",
	}}})
	info, err := c.Info(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if info.StateMessage != "x509: certificate expired" {
		t.Fatalf("got %q", info.StateMessage)
	}
}

func TestKubeEndpointSendsTheRef(t *testing.T) {
	f := &fakeDriver{endpoint: &driverv1.KubeEndpointResponse{Url: "http://127.0.0.1:1/x"}}
	c := startFake(t, f)
	if _, err := c.KubeEndpoint(context.Background(), "node-1.example.com"); err != nil {
		t.Fatal(err)
	}
	if f.lastRef != "node-1.example.com" {
		t.Fatalf("driver saw ref %q", f.lastRef)
	}
}

func TestKubeEndpointRejectsEmptyRefWithoutCallingTheDriver(t *testing.T) {
	f := &fakeDriver{endpoint: &driverv1.KubeEndpointResponse{Url: "http://127.0.0.1:1/x"}}
	c := startFake(t, f)
	if _, err := c.KubeEndpoint(context.Background(), ""); err == nil {
		t.Fatal("want an error for an empty ref")
	}
	if f.calls != 0 {
		t.Fatalf("driver saw %d calls, want 0", f.calls)
	}
}

func TestKubeEndpointBuildsRestConfig(t *testing.T) {
	c := startFake(t, &fakeDriver{endpoint: &driverv1.KubeEndpointResponse{
		Url: "https://127.0.0.1:1234/targets/a", CaPem: []byte("PEM"), BearerToken: "tok",
	}})
	cfg, err := c.KubeEndpoint(context.Background(), "a")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Host != "https://127.0.0.1:1234/targets/a" || string(cfg.CAData) != "PEM" || cfg.BearerToken != "tok" {
		t.Fatalf("got %+v", cfg)
	}
}

func TestDialDoesNotFailWhenDriverIsDown(t *testing.T) {
	c, err := Dial("local", "127.0.0.1:1") // nothing listens here
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer func() { _ = c.Close() }()
	if c.Name() != "local" {
		t.Fatalf("Name = %q", c.Name())
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if _, err := c.Info(ctx); err == nil {
		t.Fatal("Info succeeded against a dead address")
	}
}

func TestKubeEndpointRejectsEmptyOrMalformedURL(t *testing.T) {
	for _, u := range []string{"", "127.0.0.1:1234/targets/a", "ftp://127.0.0.1/targets/a", "https:///targets/a", "http://%zz"} {
		c := startFake(t, &fakeDriver{endpoint: &driverv1.KubeEndpointResponse{Url: u, BearerToken: "tok"}})
		if cfg, err := c.KubeEndpoint(context.Background(), "a"); err == nil {
			t.Errorf("url %q: got Host %q, want an error", u, cfg.Host)
		}
	}
}

func TestKubeEndpointAcceptsHTTPURL(t *testing.T) {
	c := startFake(t, &fakeDriver{endpoint: &driverv1.KubeEndpointResponse{Url: "http://127.0.0.1:9091/targets/a"}})
	cfg, err := c.KubeEndpoint(context.Background(), "a")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Host != "http://127.0.0.1:9091/targets/a" {
		t.Fatalf("got %+v", cfg)
	}
}
