package teleport

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	driverv1 "github.com/giantswarm/access-prober/gen/accessprober/driver/v1"
)

func TestClassify(t *testing.T) {
	tests := []struct {
		name         string
		pingErr      error
		session      sessionStatus
		recovering   bool
		exits        int
		exitsHealthy int
		lastExit     string
		wantState    driverv1.BackendState
		wantMessage  string
	}{
		{
			name:        "ping failed",
			pingErr:     errors.New("connection refused"),
			session:     sessionStatus{status: statusHealthy},
			wantState:   driverv1.BackendState_BACKEND_STATE_UNREACHABLE,
			wantMessage: "connection refused",
		},
		{
			name:      "session healthy",
			session:   sessionStatus{status: statusHealthy},
			wantState: driverv1.BackendState_BACKEND_STATE_HEALTHY,
		},
		{
			name:        "session unhealthy",
			session:     sessionStatus{status: statusUnhealthy, reason: "token rejected"},
			wantState:   driverv1.BackendState_BACKEND_STATE_REJECTED,
			wantMessage: "token rejected",
		},
		{
			name:         "exited since healthy",
			exits:        2,
			exitsHealthy: 1,
			lastExit:     "exit status 1",
			wantState:    driverv1.BackendState_BACKEND_STATE_REJECTED,
			wantMessage:  "tbot exited: exit status 1",
		},
		{
			name:        "first start",
			session:     sessionStatus{},
			wantState:   driverv1.BackendState_BACKEND_STATE_UNSPECIFIED,
			wantMessage: "tbot is starting",
		},
		{
			name:        "initializing",
			session:     sessionStatus{status: statusInitializing},
			wantState:   driverv1.BackendState_BACKEND_STATE_UNSPECIFIED,
			wantMessage: "tbot is starting",
		},
		{
			name:         "exits already seen while healthy",
			exits:        1,
			exitsHealthy: 1,
			wantState:    driverv1.BackendState_BACKEND_STATE_UNSPECIFIED,
			wantMessage:  "tbot is starting",
		},
		{
			name:        "recovering with a reason",
			session:     sessionStatus{status: statusUnhealthy, reason: "watching for CA rotations"},
			recovering:  true,
			wantState:   driverv1.BackendState_BACKEND_STATE_UNSPECIFIED,
			wantMessage: "recovering after an outage: watching for CA rotations",
		},
		{
			name:        "recovering with no reason",
			session:     sessionStatus{},
			recovering:  true,
			wantState:   driverv1.BackendState_BACKEND_STATE_UNSPECIFIED,
			wantMessage: "recovering after an outage",
		},
		{
			name:         "recovering after tbot exited",
			recovering:   true,
			exits:        2,
			exitsHealthy: 1,
			lastExit:     "exit status 1",
			wantState:    driverv1.BackendState_BACKEND_STATE_UNSPECIFIED,
			wantMessage:  "recovering after an outage: tbot exited: exit status 1",
		},
		{
			name:        "recovering but the ping failed",
			pingErr:     errors.New("connection refused"),
			session:     sessionStatus{status: statusUnhealthy, reason: "x"},
			recovering:  true,
			wantState:   driverv1.BackendState_BACKEND_STATE_UNREACHABLE,
			wantMessage: "connection refused",
		},
		{
			name:       "recovering but the session is healthy",
			session:    sessionStatus{status: statusHealthy},
			recovering: true,
			wantState:  driverv1.BackendState_BACKEND_STATE_HEALTHY,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			state, msg := classify(tt.pingErr, tt.session, tt.recovering, tt.exits, tt.exitsHealthy, tt.lastExit)
			if state != tt.wantState || msg != tt.wantMessage {
				t.Fatalf("classify = (%v, %q), want (%v, %q)", state, msg, tt.wantState, tt.wantMessage)
			}
		})
	}
}

type fakeTbot struct {
	mu       sync.Mutex
	running  bool
	exits    int
	lastExit string
}

func (f *fakeTbot) status() (bool, int, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.running, f.exits, f.lastExit
}

type fixture struct {
	ping   *httptest.Server
	readyz *httptest.Server
	body   *string
	code   *int
	mu     *sync.Mutex
	// pingDown makes the ping server answer HTTP 500, which the poller counts as
	// a failed ping.
	pingDown atomic.Bool
}

func newFixture(t *testing.T, pingBody, readyzBody string, readyzCode int) *fixture {
	t.Helper()
	f := &fixture{body: &readyzBody, code: &readyzCode, mu: &sync.Mutex{}}
	f.ping = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if f.pingDown.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(pingBody))
	}))
	f.readyz = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		w.WriteHeader(*f.code)
		_, _ = w.Write([]byte(*f.body))
	}))
	t.Cleanup(f.ping.Close)
	t.Cleanup(f.readyz.Close)
	return f
}

func (f *fixture) setReadyz(body string, code int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	*f.body, *f.code = body, code
}

func TestCrashLoopStaysRejected(t *testing.T) {
	f := newFixture(t, `{"server_version":"18.11.13"}`, `{}`, http.StatusServiceUnavailable)
	tb := &fakeTbot{running: true, exits: 3, lastExit: "exit status 1"}
	p := NewPoller(f.ping.URL, f.readyz.URL, []string{OutputName(0)}, tb.status, nil)

	p.poll(context.Background())
	if got := p.Snapshot().State; got != driverv1.BackendState_BACKEND_STATE_REJECTED {
		t.Fatalf("State = %v, want REJECTED", got)
	}

	f.setReadyz(`{"status":"healthy","services":{"identity":{"status":"healthy"}}}`, http.StatusOK)
	p.poll(context.Background())
	if got := p.Snapshot().State; got != driverv1.BackendState_BACKEND_STATE_HEALTHY {
		t.Fatalf("State = %v, want HEALTHY", got)
	}

	// Silent again, but no exit since the healthy poll.
	f.setReadyz(`{}`, http.StatusServiceUnavailable)
	p.poll(context.Background())
	if got := p.Snapshot().State; got != driverv1.BackendState_BACKEND_STATE_UNSPECIFIED {
		t.Fatalf("State = %v, want UNSPECIFIED", got)
	}
}

func TestTargetOutputsDoNotAffectSession(t *testing.T) {
	f := newFixture(t, `{"server_version":"18.11.13"}`,
		`{"status":"unhealthy","services":{"identity":{"status":"healthy"},"kube-0":{"status":"unhealthy","reason":"unable to fetch cluster"}}}`,
		http.StatusServiceUnavailable)
	tb := &fakeTbot{running: true}
	p := NewPoller(f.ping.URL, f.readyz.URL, []string{"kube-0", "kube-1"}, tb.status, nil)

	p.poll(context.Background())
	s := p.Snapshot()
	if s.State != driverv1.BackendState_BACKEND_STATE_HEALTHY {
		t.Fatalf("State = %v, want HEALTHY", s.State)
	}
	want := TargetStatus{Known: true, Healthy: false, Reason: "unable to fetch cluster"}
	if got := s.Targets["kube-0"]; got != want {
		t.Fatalf("Targets[kube-0] = %+v, want %+v", got, want)
	}
	if got := s.Targets["kube-1"]; got.Known {
		t.Fatalf("Targets[kube-1] = %+v, want not known", got)
	}
}

func TestSessionStatusFromReadyz(t *testing.T) {
	tests := []struct {
		name        string
		readyz      string
		wantState   driverv1.BackendState
		wantMessage string
	}{
		{
			name:      "only outputs, one unhealthy and one healthy",
			readyz:    `{"status":"unhealthy","services":{"kube-0":{"status":"unhealthy","reason":"a"},"kube-1":{"status":"healthy"}}}`,
			wantState: driverv1.BackendState_BACKEND_STATE_HEALTHY,
		},
		{
			name:        "only outputs, all initializing",
			readyz:      `{"status":"unhealthy","services":{"kube-0":{"status":"initializing"},"kube-1":{"status":"initializing"}}}`,
			wantState:   driverv1.BackendState_BACKEND_STATE_UNSPECIFIED,
			wantMessage: "tbot is starting",
		},
		{
			name:        "only outputs, all unhealthy",
			readyz:      `{"status":"unhealthy","services":{"kube-1":{"status":"unhealthy","reason":"b"},"kube-0":{"status":"unhealthy","reason":"a"}}}`,
			wantState:   driverv1.BackendState_BACKEND_STATE_REJECTED,
			wantMessage: "every target output is unhealthy: a",
		},
		{
			name:        "no services, top level unhealthy",
			readyz:      `{"status":"unhealthy"}`,
			wantState:   driverv1.BackendState_BACKEND_STATE_REJECTED,
			wantMessage: "tbot reports its overall status unhealthy",
		},
		{
			name:        "several session services unhealthy: first by name",
			readyz:      `{"status":"unhealthy","services":{"zeta":{"status":"unhealthy","reason":"z"},"alpha":{"status":"unhealthy","reason":"a"},"mid":{"status":"unhealthy","reason":"m"}}}`,
			wantState:   driverv1.BackendState_BACKEND_STATE_REJECTED,
			wantMessage: "a",
		},
		{
			name:        "session service unhealthy without a reason",
			readyz:      `{"status":"unhealthy","services":{"identity":{"status":"unhealthy"}}}`,
			wantState:   driverv1.BackendState_BACKEND_STATE_REJECTED,
			wantMessage: "tbot reports identity unhealthy",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t, `{}`, tt.readyz, http.StatusServiceUnavailable)
			tb := &fakeTbot{running: true}
			p := NewPoller(f.ping.URL, f.readyz.URL, []string{"kube-0", "kube-1"}, tb.status, nil)
			p.poll(context.Background())
			s := p.Snapshot()
			if s.State != tt.wantState || s.Message != tt.wantMessage {
				t.Fatalf("snapshot = (%v, %q), want (%v, %q)", s.State, s.Message, tt.wantState, tt.wantMessage)
			}
		})
	}
}

func TestExitAfterHealthyThenSilenceIsRejected(t *testing.T) {
	f := newFixture(t, `{}`, `{"status":"healthy","services":{"identity":{"status":"healthy"}}}`, http.StatusOK)
	tb := &fakeTbot{running: true}
	p := NewPoller(f.ping.URL, f.readyz.URL, nil, tb.status, nil)

	p.poll(context.Background())
	if got := p.Snapshot().State; got != driverv1.BackendState_BACKEND_STATE_HEALTHY {
		t.Fatalf("State = %v, want HEALTHY", got)
	}

	tb.mu.Lock()
	tb.running, tb.exits, tb.lastExit = false, 1, "exit code 1: boom"
	tb.mu.Unlock()
	f.setReadyz(`{}`, http.StatusServiceUnavailable)
	p.poll(context.Background())
	s := p.Snapshot()
	if s.State != driverv1.BackendState_BACKEND_STATE_REJECTED || s.Message != "tbot exited: exit code 1: boom" {
		t.Fatalf("snapshot = (%v, %q), want REJECTED \"tbot exited: exit code 1: boom\"", s.State, s.Message)
	}
}

// An exit that happens while /readyz is being answered healthy must still
// count as an exit since the session was last healthy.
func TestExitDuringHealthyPollCounts(t *testing.T) {
	tb := &fakeTbot{running: true}
	var mu sync.Mutex
	silent := false
	ping := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{}`)) }))
	t.Cleanup(ping.Close)
	readyz := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if silent {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		// tbot exits while this healthy answer is on its way.
		tb.mu.Lock()
		tb.running, tb.exits, tb.lastExit = false, 1, "exit code 1"
		tb.mu.Unlock()
		_, _ = w.Write([]byte(`{"status":"healthy","services":{"identity":{"status":"healthy"}}}`))
	}))
	t.Cleanup(readyz.Close)
	p := NewPoller(ping.URL, readyz.URL, nil, tb.status, nil)

	p.poll(context.Background())
	mu.Lock()
	silent = true
	mu.Unlock()
	p.poll(context.Background())
	if got := p.Snapshot().State; got != driverv1.BackendState_BACKEND_STATE_REJECTED {
		t.Fatalf("State = %v, want REJECTED", got)
	}
}

func TestCancelledPollKeepsSnapshot(t *testing.T) {
	f := newFixture(t, `{"server_version":"18.11.13"}`, `{"status":"healthy","services":{"identity":{"status":"healthy"}}}`, http.StatusOK)
	tb := &fakeTbot{running: true}
	p := NewPoller(f.ping.URL, f.readyz.URL, nil, tb.status, nil)
	p.poll(context.Background())
	before := p.Snapshot()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	p.poll(ctx)
	after := p.Snapshot()
	if after.State != before.State || after.Message != before.Message || after.ProxyVersion != before.ProxyVersion {
		t.Fatalf("snapshot after a cancelled poll = %+v, want %+v", after, before)
	}
}

func TestEmptyServerVersionKeepsLastVersion(t *testing.T) {
	var mu sync.Mutex
	pingBody := `{"server_version":"18.11.13"}`
	ping := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		_, _ = w.Write([]byte(pingBody))
	}))
	t.Cleanup(ping.Close)
	f := newFixture(t, `{}`, `{"status":"healthy","services":{"identity":{"status":"healthy"}}}`, http.StatusOK)
	tb := &fakeTbot{running: true}
	p := NewPoller(ping.URL, f.readyz.URL, nil, tb.status, nil)

	p.poll(context.Background())
	mu.Lock()
	pingBody = `{}`
	mu.Unlock()
	p.poll(context.Background())
	s := p.Snapshot()
	if s.State != driverv1.BackendState_BACKEND_STATE_HEALTHY || s.ProxyVersion != "18.11.13" {
		t.Fatalf("snapshot = %+v, want HEALTHY with kept version", s)
	}
}

func TestRunPollsUntilCancelled(t *testing.T) {
	var polls atomic.Int64
	ping := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"server_version":"18.11.13"}`))
	}))
	t.Cleanup(ping.Close)
	readyz := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		polls.Add(1)
		_, _ = w.Write([]byte(`{"status":"healthy","services":{"identity":{"status":"healthy"},"kube-0":{"status":"healthy"}}}`))
	}))
	t.Cleanup(readyz.Close)
	tb := &fakeTbot{running: true}
	p := NewPoller(ping.URL, readyz.URL, []string{"kube-0"}, tb.status, nil)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		for ctx.Err() == nil {
			s := p.Snapshot()
			_ = s.Targets["kube-0"]
		}
	}()
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		p.Run(ctx, 20*time.Millisecond)
	}()

	deadline := time.Now().Add(5 * time.Second)
	for polls.Load() < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("after 5s: %d polls, want at least 2", polls.Load())
		}
		time.Sleep(5 * time.Millisecond)
	}
	if s := p.Snapshot(); s.State != driverv1.BackendState_BACKEND_STATE_HEALTHY || !s.Targets["kube-0"].Healthy {
		t.Errorf("snapshot = %+v, want HEALTHY with kube-0 healthy", s)
	}
	cancel()
	select {
	case <-runDone:
	case <-time.After(time.Second):
		t.Fatal("Run did not return within 1s of cancel")
	}
	<-readerDone
}

func TestRunWithoutIntervalDoesNotPanic(t *testing.T) {
	f := newFixture(t, `{}`, `{}`, http.StatusServiceUnavailable)
	tb := &fakeTbot{running: true}
	p := NewPoller(f.ping.URL, f.readyz.URL, nil, tb.status, nil)
	for _, interval := range []time.Duration{0, -time.Second} {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		p.Run(ctx, interval)
		cancel()
	}
}

func TestPingFailureKeepsLastVersion(t *testing.T) {
	f := newFixture(t, `{"server_version":"18.11.13"}`, `{"status":"healthy","services":{"identity":{"status":"healthy"}}}`, http.StatusOK)
	tb := &fakeTbot{running: true}
	p := NewPoller(f.ping.URL, f.readyz.URL, nil, tb.status, nil)

	p.poll(context.Background())
	if got := p.Snapshot().ProxyVersion; got != "18.11.13" {
		t.Fatalf("ProxyVersion = %q", got)
	}
	f.ping.Close()
	p.poll(context.Background())
	s := p.Snapshot()
	if s.State != driverv1.BackendState_BACKEND_STATE_UNREACHABLE || s.ProxyVersion != "18.11.13" {
		t.Fatalf("snapshot = %+v, want UNREACHABLE with kept version", s)
	}
}

func TestSnapshotBeforeFirstPoll(t *testing.T) {
	p := NewPoller("http://127.0.0.1:1", "http://127.0.0.1:1", []string{"kube-0"},
		func() (bool, int, string) { return false, 0, "" }, nil)
	s := p.Snapshot()
	if s.State != driverv1.BackendState_BACKEND_STATE_UNSPECIFIED || s.ProxyVersion != "" {
		t.Fatalf("snapshot = %+v", s)
	}
}

func TestMessageIsTruncated(t *testing.T) {
	reason := strings.Repeat("x", 5000)
	f := newFixture(t, `{}`, `{"services":{"identity":{"status":"unhealthy","reason":"`+reason+`"}}}`, http.StatusServiceUnavailable)
	tb := &fakeTbot{running: true}
	p := NewPoller(f.ping.URL, f.readyz.URL, nil, tb.status, nil)
	p.poll(context.Background())
	s := p.Snapshot()
	if s.State != driverv1.BackendState_BACKEND_STATE_REJECTED {
		t.Fatalf("State = %v", s.State)
	}
	if n := len([]rune(s.Message)); n == 0 || n > 200 {
		t.Fatalf("message length = %d, want 1..200", n)
	}
}

func TestSnapshotIsACopy(t *testing.T) {
	f := newFixture(t, `{}`, `{"services":{"kube-0":{"status":"healthy"}}}`, http.StatusOK)
	tb := &fakeTbot{running: true}
	p := NewPoller(f.ping.URL, f.readyz.URL, []string{"kube-0"}, tb.status, nil)
	p.poll(context.Background())
	s := p.Snapshot()
	s.Targets["kube-0"] = TargetStatus{}
	if !p.Snapshot().Targets["kube-0"].Healthy {
		t.Fatal("mutating a snapshot changed the poller's state")
	}
}

func TestReasonWhitespaceIsCollapsed(t *testing.T) {
	const raw = `unable to fetch cluster \"x\" by name\n\tkubernetes cluster \"x\" not found`
	const want = `unable to fetch cluster "x" by name kubernetes cluster "x" not found`

	f := newFixture(t, `{}`, `{"status":"unhealthy","services":{"identity":{"status":"healthy"},"kube-0":{"status":"unhealthy","reason":"`+raw+`"}}}`, http.StatusServiceUnavailable)
	tb := &fakeTbot{running: true}
	p := NewPoller(f.ping.URL, f.readyz.URL, []string{"kube-0"}, tb.status, nil)
	p.poll(context.Background())
	if got := p.Snapshot().Targets["kube-0"].Reason; got != want {
		t.Errorf("target reason = %q, want %q", got, want)
	}

	f = newFixture(t, `{}`, `{"services":{"identity":{"status":"unhealthy","reason":"`+raw+`"}}}`, http.StatusServiceUnavailable)
	p = NewPoller(f.ping.URL, f.readyz.URL, nil, tb.status, nil)
	p.poll(context.Background())
	if got := p.Snapshot().Message; got != want {
		t.Errorf("message = %q, want %q", got, want)
	}
}

const (
	readyzHealthy       = `{"status":"healthy","services":{"identity":{"status":"healthy"},"ca-rotation":{"status":"healthy"}}}`
	readyzCARotation    = `{"status":"unhealthy","services":{"identity":{"status":"healthy"},"ca-rotation":{"status":"unhealthy","reason":"watching for CA rotations"}}}`
	readyzAccessDenied  = `{"status":"unhealthy","services":{"identity":{"status":"unhealthy","reason":"access denied"}}}`
	recoveringPrefix    = "recovering after an outage"
	recoveringCAMessage = recoveringPrefix + ": watching for CA rotations"
)

// stepClock is a clock the test advances by hand.
type stepClock struct{ t time.Time }

func (c *stepClock) now() time.Time          { return c.t }
func (c *stepClock) advance(d time.Duration) { c.t = c.t.Add(d) }

func newClockedPoller(t *testing.T, f *fixture, tb *fakeTbot) (*Poller, *stepClock) {
	t.Helper()
	clock := &stepClock{t: time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)}
	p := NewPoller(f.ping.URL, f.readyz.URL, nil, tb.status, nil)
	p.now = clock.now
	return p, clock
}

func expectPoll(t *testing.T, p *Poller, step string, wantState driverv1.BackendState, wantMessage string) {
	t.Helper()
	p.poll(context.Background())
	s := p.Snapshot()
	if s.State != wantState || s.Message != wantMessage {
		t.Fatalf("%s: snapshot = (%v, %q), want (%v, %q)", step, s.State, s.Message, wantState, wantMessage)
	}
}

func TestRecoveringAfterAnOutageIsNotRejected(t *testing.T) {
	f := newFixture(t, `{}`, readyzHealthy, http.StatusOK)
	p, clock := newClockedPoller(t, f, &fakeTbot{running: true})

	expectPoll(t, p, "1 healthy", driverv1.BackendState_BACKEND_STATE_HEALTHY, "")

	f.pingDown.Store(true)
	p.poll(context.Background())
	if got := p.Snapshot().State; got != driverv1.BackendState_BACKEND_STATE_UNREACHABLE {
		t.Fatalf("2 ping fails: State = %v, want UNREACHABLE", got)
	}

	f.pingDown.Store(false)
	f.setReadyz(readyzCARotation, http.StatusServiceUnavailable)
	expectPoll(t, p, "3 ping back, ca-rotation unhealthy", driverv1.BackendState_BACKEND_STATE_UNSPECIFIED, recoveringCAMessage)

	clock.advance(time.Minute)
	expectPoll(t, p, "4 one minute later", driverv1.BackendState_BACKEND_STATE_UNSPECIFIED, recoveringCAMessage)

	f.setReadyz(readyzHealthy, http.StatusOK)
	expectPoll(t, p, "5 healthy", driverv1.BackendState_BACKEND_STATE_HEALTHY, "")

	f.setReadyz(readyzAccessDenied, http.StatusServiceUnavailable)
	expectPoll(t, p, "6 a real refusal", driverv1.BackendState_BACKEND_STATE_REJECTED, "access denied")
}

func TestRecoveryGraceRunsOut(t *testing.T) {
	f := newFixture(t, `{}`, readyzHealthy, http.StatusOK)
	p, clock := newClockedPoller(t, f, &fakeTbot{running: true})

	expectPoll(t, p, "healthy", driverv1.BackendState_BACKEND_STATE_HEALTHY, "")
	f.pingDown.Store(true)
	p.poll(context.Background())
	f.pingDown.Store(false)
	f.setReadyz(readyzAccessDenied, http.StatusServiceUnavailable)
	expectPoll(t, p, "ping back", driverv1.BackendState_BACKEND_STATE_UNSPECIFIED, recoveringPrefix+": access denied")

	clock.advance(2*time.Minute + time.Second)
	expectPoll(t, p, "after the grace", driverv1.BackendState_BACKEND_STATE_REJECTED, "access denied")
}

func TestASecondOutageRestartsTheGrace(t *testing.T) {
	f := newFixture(t, `{}`, readyzHealthy, http.StatusOK)
	p, clock := newClockedPoller(t, f, &fakeTbot{running: true})

	expectPoll(t, p, "healthy", driverv1.BackendState_BACKEND_STATE_HEALTHY, "")
	f.pingDown.Store(true)
	p.poll(context.Background())
	f.pingDown.Store(false)
	f.setReadyz(readyzAccessDenied, http.StatusServiceUnavailable)
	expectPoll(t, p, "first return at T", driverv1.BackendState_BACKEND_STATE_UNSPECIFIED, recoveringPrefix+": access denied")

	clock.advance(90 * time.Second)
	f.pingDown.Store(true)
	p.poll(context.Background())
	if got := p.Snapshot().State; got != driverv1.BackendState_BACKEND_STATE_UNREACHABLE {
		t.Fatalf("second outage: State = %v, want UNREACHABLE", got)
	}
	f.pingDown.Store(false)
	expectPoll(t, p, "second return", driverv1.BackendState_BACKEND_STATE_UNSPECIFIED, recoveringPrefix+": access denied")

	clock.advance(90 * time.Second)
	expectPoll(t, p, "90s after the second return", driverv1.BackendState_BACKEND_STATE_UNSPECIFIED, recoveringPrefix+": access denied")

	clock.advance(31 * time.Second)
	expectPoll(t, p, "121s after the second return", driverv1.BackendState_BACKEND_STATE_REJECTED, "access denied")
}

func TestStartDuringAnOutage(t *testing.T) {
	f := newFixture(t, `{}`, `{}`, http.StatusServiceUnavailable)
	tb := &fakeTbot{running: true}
	p, _ := newClockedPoller(t, f, tb)

	f.pingDown.Store(true)
	p.poll(context.Background())
	if got := p.Snapshot().State; got != driverv1.BackendState_BACKEND_STATE_UNREACHABLE {
		t.Fatalf("State = %v, want UNREACHABLE", got)
	}

	f.pingDown.Store(false)
	tb.mu.Lock()
	tb.exits, tb.lastExit = 1, "exit status 1"
	tb.mu.Unlock()
	p.poll(context.Background())
	s := p.Snapshot()
	if s.State != driverv1.BackendState_BACKEND_STATE_UNSPECIFIED || !strings.HasPrefix(s.Message, recoveringPrefix) {
		t.Fatalf("snapshot = (%v, %q), want UNSPECIFIED starting %q", s.State, s.Message, recoveringPrefix)
	}
}
