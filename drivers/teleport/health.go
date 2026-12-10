package teleport

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	driverv1 "github.com/giantswarm/access-prober/gen/accessprober/driver/v1"
)

const (
	pingTimeout   = 3 * time.Second
	readyzTimeout = 2 * time.Second
	// recoveryGrace is how long after the proxy answers again a session that is
	// not healthy still counts as recovering from an outage, not as refused.
	recoveryGrace = 2 * time.Minute
	maxMessage    = 200
	maxBody       = 1 << 20

	statusHealthy      = "healthy"
	statusUnhealthy    = "unhealthy"
	statusInitializing = "initializing"
)

// TargetStatus is what tbot's /readyz says about one output.
type TargetStatus struct {
	Known   bool // /readyz mentioned the output
	Healthy bool
	Reason  string
}

// Snapshot is the driver's view of its own session with Teleport.
type Snapshot struct {
	State        driverv1.BackendState
	Message      string                  // at most 200 characters
	ProxyVersion string                  // last seen; kept while the proxy is unreachable
	Targets      map[string]TargetStatus // by output name
}

// sessionStatus is the state of tbot's own services. An empty status means
// /readyz said nothing usable.
type sessionStatus struct {
	status string
	reason string
}

// Poller polls tbot's /readyz and the proxy's ping and keeps a Snapshot.
type Poller struct {
	pingURL   string
	readyzURL string
	outputs   map[string]bool
	tbot      func() (running bool, exits int, lastExit string)
	client    *http.Client
	now       func() time.Time

	mu           sync.Mutex
	snap         Snapshot
	exitsHealthy int // exit count at the last poll whose session was healthy
	// outagePending is set when a ping fails and cleared by a poll that sees the
	// ping succeed and the session healthy. reachableSince is the time of the
	// first successful ping after a failed one; zero while the ping fails.
	outagePending  bool
	reachableSince time.Time
}

// NewPoller returns a Poller. tbot reports whether the child is alive, how
// often it has exited and how it last exited; it is Supervisor.Status. A nil
// client means a default http.Client.
func NewPoller(pingURL, readyzURL string, outputs []string, tbot func() (running bool, exits int, lastExit string), client *http.Client) *Poller {
	if client == nil {
		client = &http.Client{}
	}
	set := make(map[string]bool, len(outputs))
	for _, o := range outputs {
		set[o] = true
	}
	return &Poller{
		pingURL:   pingURL,
		readyzURL: readyzURL,
		outputs:   set,
		tbot:      tbot,
		client:    client,
		now:       time.Now,
		snap:      Snapshot{State: driverv1.BackendState_BACKEND_STATE_UNSPECIFIED, Targets: map[string]TargetStatus{}},
	}
}

// Run polls at once, then every interval, until ctx is done. An interval of 0
// or less means 10 seconds.
func (p *Poller) Run(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = defaultPollInterval
	}
	p.poll(ctx)
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			p.poll(ctx)
		}
	}
}

// Snapshot returns a copy of the latest snapshot; it never touches the network.
func (p *Poller) Snapshot() Snapshot {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := p.snap
	s.Targets = make(map[string]TargetStatus, len(p.snap.Targets))
	for k, v := range p.snap.Targets {
		s.Targets[k] = v
	}
	return s
}

// poll takes one reading. tbot's exit count is read before /readyz, so an exit
// during the poll still counts as an exit since the session was last healthy.
// A poll whose ctx is done by the end leaves the snapshot as it was.
func (p *Poller) poll(ctx context.Context) {
	_, exits, lastExit := p.tbot()
	version, pingErr := p.ping(ctx)
	session, targets := p.readyz(ctx)
	if ctx.Err() != nil {
		return
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if session.status == statusHealthy {
		p.exitsHealthy = exits
	}
	now := p.now()
	switch {
	case pingErr != nil:
		p.outagePending = true
		p.reachableSince = time.Time{}
	case p.outagePending && p.reachableSince.IsZero():
		p.reachableSince = now
	}
	recovering := pingErr == nil && p.outagePending && now.Sub(p.reachableSince) < recoveryGrace
	if pingErr == nil && session.status == statusHealthy {
		p.outagePending = false
		p.reachableSince = time.Time{}
	}
	state, msg := classify(pingErr, session, recovering, exits, p.exitsHealthy, lastExit)
	p.snap.State = state
	p.snap.Message = truncate(msg, maxMessage)
	if pingErr == nil && version != "" {
		p.snap.ProxyVersion = version
	}
	p.snap.Targets = targets
}

// classify is the state table: a pure function of the ping result, the
// session status, whether the proxy has only just become reachable again after
// an outage (recovering) and tbot's exit counts.
func classify(pingErr error, session sessionStatus, recovering bool, exits, exitsHealthy int, lastExit string) (driverv1.BackendState, string) {
	switch {
	case pingErr != nil:
		return driverv1.BackendState_BACKEND_STATE_UNREACHABLE, pingErr.Error()
	case session.status == statusHealthy:
		return driverv1.BackendState_BACKEND_STATE_HEALTHY, ""
	case recovering:
		msg := "recovering after an outage"
		switch {
		case session.reason != "":
			msg += ": " + session.reason
		case exits > exitsHealthy:
			msg += ": tbot exited: " + lastExit
		}
		return driverv1.BackendState_BACKEND_STATE_UNSPECIFIED, msg
	case session.status == statusUnhealthy:
		return driverv1.BackendState_BACKEND_STATE_REJECTED, session.reason
	case exits > exitsHealthy:
		return driverv1.BackendState_BACKEND_STATE_REJECTED, "tbot exited: " + lastExit
	default:
		return driverv1.BackendState_BACKEND_STATE_UNSPECIFIED, "tbot is starting"
	}
}

func (p *Poller) get(ctx context.Context, url string, timeout time.Duration) (int, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, nil, err
	}
	resp, err := p.client.Do(req) //nolint:gosec // G704: the URL is the configured proxy or tbot diag address, not probe input.
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	return resp.StatusCode, body, err
}

func (p *Poller) ping(ctx context.Context) (string, error) {
	code, body, err := p.get(ctx, p.pingURL, pingTimeout)
	if err != nil {
		return "", err
	}
	if code != http.StatusOK {
		return "", fmt.Errorf("proxy ping returned HTTP %d", code)
	}
	var v struct {
		ServerVersion string `json:"server_version"`
	}
	if err := json.Unmarshal(body, &v); err != nil {
		return "", fmt.Errorf("proxy ping body is not JSON: %w", err)
	}
	return v.ServerVersion, nil
}

type readyzService struct {
	Status string `json:"status"`
	Reason string `json:"reason"`
}

// readyz returns the session status and the target statuses. Anything it
// cannot read counts as silence: an empty session status and no known targets.
//
// The session status comes from the session services (those not named in
// outputs) if /readyz reports any. Without any services the top-level status
// stands in. If only target outputs are reported, the session is healthy when
// one of them is, unhealthy when all of them are, and initializing otherwise:
// tbot's top-level status is unhealthy as soon as one output is not healthy,
// so it cannot stand in for the session then.
func (p *Poller) readyz(ctx context.Context) (sessionStatus, map[string]TargetStatus) {
	targets := map[string]TargetStatus{}
	_, body, err := p.get(ctx, p.readyzURL, readyzTimeout)
	if err != nil {
		return sessionStatus{}, targets
	}
	var r struct {
		Status   string                   `json:"status"`
		Services map[string]readyzService `json:"services"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return sessionStatus{}, targets
	}

	var session, outputs []string
	for _, name := range slices.Sorted(maps.Keys(r.Services)) {
		s := r.Services[name]
		if p.outputs[name] {
			targets[name] = TargetStatus{Known: true, Healthy: s.Status == statusHealthy, Reason: compactSpace(s.Reason)}
			outputs = append(outputs, name)
			continue
		}
		session = append(session, name)
	}

	switch {
	case len(session) > 0:
		result := sessionStatus{status: statusHealthy}
		for _, name := range session {
			s := r.Services[name]
			switch normalize(s.Status) {
			case statusUnhealthy:
				return sessionStatus{status: statusUnhealthy, reason: reasonOr(compactSpace(s.Reason), name)}, targets
			case statusInitializing:
				result.status = statusInitializing
			}
		}
		return result, targets
	case len(outputs) > 0:
		unhealthy := 0
		for _, name := range outputs {
			switch normalize(r.Services[name].Status) {
			case statusHealthy:
				return sessionStatus{status: statusHealthy}, targets
			case statusUnhealthy:
				unhealthy++
			}
		}
		if unhealthy == len(outputs) {
			first := outputs[0]
			return sessionStatus{
				status: statusUnhealthy,
				reason: "every target output is unhealthy: " + reasonOr(compactSpace(r.Services[first].Reason), first),
			}, targets
		}
		return sessionStatus{status: statusInitializing}, targets
	case r.Status == "":
		return sessionStatus{}, targets
	default:
		s := sessionStatus{status: normalize(r.Status)}
		if s.status == statusUnhealthy {
			s.reason = "tbot reports its overall status unhealthy"
		}
		return s, targets
	}
}

// reasonOr returns reason, or a stand-in naming what tbot reports unhealthy, so
// that a rejected session never carries an empty message.
func reasonOr(reason, what string) string {
	if reason != "" {
		return reason
	}
	return "tbot reports " + what + " unhealthy"
}

func normalize(s string) string {
	switch s {
	case statusHealthy, statusUnhealthy:
		return s
	}
	return statusInitializing
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// compactSpace replaces each run of whitespace with one space and trims: tbot's
// reasons carry newlines and tabs.
func compactSpace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}
