// Package driver is the core-side client of the driver contract: the only way
// the core reaches a backend.
package driver

import (
	"cmp"
	"context"
	"fmt"
	"net"
	"net/url"
	"slices"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/backoff"
	"google.golang.org/grpc/credentials/insecure"
	"k8s.io/client-go/rest"

	driverv1 "github.com/giantswarm/access-prober/gen/accessprober/driver/v1"
	"github.com/giantswarm/access-prober/internal/check"
)

var _ check.Backend = (*Client)(nil)

var capabilityNames = map[driverv1.Capability]check.Capability{
	driverv1.Capability_CAPABILITY_KUBE:         check.CapabilityKube,
	driverv1.Capability_CAPABILITY_NODE:         check.CapabilityNode,
	driverv1.Capability_CAPABILITY_CREDENTIALS:  check.CapabilityCredentials,
	driverv1.Capability_CAPABILITY_INVENTORY:    check.CapabilityInventory,
	driverv1.Capability_CAPABILITY_REGISTRATION: check.CapabilityRegistration,
}

var backendStates = map[driverv1.BackendState]check.BackendState{
	driverv1.BackendState_BACKEND_STATE_HEALTHY:     check.BackendHealthy,
	driverv1.BackendState_BACKEND_STATE_UNREACHABLE: check.BackendUnreachable,
	driverv1.BackendState_BACKEND_STATE_REJECTED:    check.BackendRejected,
}

// Client talks to one driver over gRPC.
type Client struct {
	name   string
	conn   *grpc.ClientConn
	driver driverv1.DriverServiceClient
}

// reconnectBackoff caps gRPC's reconnect backoff (120s by default) so the
// prober sees a driver that comes back within seconds.
var reconnectBackoff = grpc.ConnectParams{
	Backoff: func() backoff.Config {
		c := backoff.DefaultConfig
		c.MaxDelay = 5 * time.Second
		return c
	}(),
	MinConnectTimeout: 5 * time.Second,
}

// Dial prepares a client for the driver at address. It neither blocks nor
// fails when the driver is down; calls fail until it is reachable.
func Dial(name, address string) (*Client, error) {
	return dialWith(name,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithConnectParams(reconnectBackoff),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "tcp", address)
		}),
	)
}

// dialWith builds a client from dial options. The gRPC target is a placeholder
// (passthrough resolver); the options supply the transport.
func dialWith(name string, opts ...grpc.DialOption) (*Client, error) {
	conn, err := grpc.NewClient("passthrough:///"+name, opts...)
	if err != nil {
		return nil, fmt.Errorf("dial driver %q: %w", name, err)
	}
	return &Client{name: name, conn: conn, driver: driverv1.NewDriverServiceClient(conn)}, nil
}

// Name returns the configured backend name.
func (c *Client) Name() string { return c.name }

// Info asks the driver what it is and what it supports. Capability values
// this client does not know are ignored. Versions come back sorted by
// component, then version, without exact duplicates. A backend status that is
// missing, unspecified or not known to this client maps to
// check.BackendUnknown.
func (c *Client) Info(ctx context.Context) (check.BackendInfo, error) {
	resp, err := c.driver.Info(ctx, &driverv1.InfoRequest{})
	if err != nil {
		return check.BackendInfo{}, fmt.Errorf("driver %q info: %w", c.name, err)
	}
	info := check.BackendInfo{
		BackendKind:   resp.GetBackendKind(),
		DriverVersion: resp.GetDriverVersion(),
		Capabilities:  map[check.Capability]bool{},
		State:         check.BackendUnknown,
		StateMessage:  resp.GetBackendStatus().GetMessage(),
	}
	for _, v := range resp.GetVersions() {
		info.Versions = append(info.Versions, check.ComponentVersion{Component: v.GetComponent(), Version: v.GetVersion()})
	}
	slices.SortFunc(info.Versions, func(a, b check.ComponentVersion) int {
		return cmp.Or(cmp.Compare(a.Component, b.Component), cmp.Compare(a.Version, b.Version))
	})
	info.Versions = slices.Compact(info.Versions)
	for _, cp := range resp.GetCapabilities() {
		if known, ok := capabilityNames[cp]; ok {
			info.Capabilities[known] = true
		}
	}
	if st, ok := backendStates[resp.GetBackendStatus().GetState()]; ok {
		info.State = st
	}
	return info, nil
}

// KubeEndpoint asks the driver for a client config reaching the API of the
// target with the given ref. An empty ref is an error and never reaches the
// driver.
func (c *Client) KubeEndpoint(ctx context.Context, ref string) (*rest.Config, error) {
	if ref == "" {
		return nil, fmt.Errorf("driver %q kube endpoint: empty target ref", c.name)
	}
	resp, err := c.driver.KubeEndpoint(ctx, &driverv1.KubeEndpointRequest{TargetRef: ref})
	if err != nil {
		return nil, fmt.Errorf("driver %q kube endpoint for %q: %w", c.name, ref, err)
	}
	if err := validateEndpointURL(resp.GetUrl()); err != nil {
		return nil, fmt.Errorf("driver %q kube endpoint for %q: %w", c.name, ref, err)
	}
	cfg := &rest.Config{Host: resp.GetUrl(), BearerToken: resp.GetBearerToken()}
	if ca := resp.GetCaPem(); len(ca) > 0 {
		cfg.CAData = ca
	}
	return cfg, nil
}

// validateEndpointURL rejects a URL client-go would not send to the driver:
// with an empty host client-go falls back to localhost.
func validateEndpointURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid url %q: %w", raw, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("url %q: scheme must be http or https", raw)
	}
	if u.Host == "" {
		return fmt.Errorf("url %q: host must not be empty", raw)
	}
	return nil
}

// Close releases the connection.
func (c *Client) Close() error { return c.conn.Close() }
