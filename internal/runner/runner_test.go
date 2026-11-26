package runner

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"k8s.io/client-go/rest"

	"github.com/giantswarm/access-prober/internal/check"
	"github.com/giantswarm/access-prober/internal/driver"
	"github.com/giantswarm/access-prober/internal/probe"
)

type fakeBackend struct {
	name  string
	info  driver.Info
	mu    sync.Mutex
	err   error
	calls atomic.Int32
}

// setErr changes what Info returns from now on.
func (b *fakeBackend) setErr(err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.err = err
}

func (b *fakeBackend) Name() string { return b.name }

func (b *fakeBackend) KubeEndpoint(context.Context, string) (*rest.Config, error) {
	return nil, errors.New("not used")
}

func (b *fakeBackend) Info(context.Context) (driver.Info, error) {
	b.calls.Add(1)
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.info, b.err
}

type fakeCheck struct {
	name     string
	kind     string
	requires []check.Capability
	run      func(context.Context, check.Input) check.Result
}

func (c fakeCheck) Name() string                 { return c.name }
func (c fakeCheck) TargetKind() string           { return c.kind }
func (c fakeCheck) Requires() []check.Capability { return c.requires }
func (c fakeCheck) Run(ctx context.Context, in check.Input) check.Result {
	return c.run(ctx, in)
}

type recSink struct {
	mu      sync.Mutex
	res     map[string][]check.Result
	up      map[string][]bool
	infos   map[string][]driver.Info
	lastDur map[string]time.Duration
}

func newSink() *recSink {
	return &recSink{
		res:     map[string][]check.Result{},
		up:      map[string][]bool{},
		infos:   map[string][]driver.Info{},
		lastDur: map[string]time.Duration{},
	}
}

func (s *recSink) RecordBackend(name string, info driver.Info, up bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.up[name] = append(s.up[name], up)
	s.infos[name] = append(s.infos[name], info)
}

func (s *recSink) RecordResult(p probe.Probe, r check.Result, d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.res[p.ID()] = append(s.res[p.ID()], r)
	s.lastDur[p.ID()] = d
}

func (s *recSink) results(id string) []check.Result {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]check.Result(nil), s.res[id]...)
}

func (s *recSink) backendUp(name string) []bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]bool(nil), s.up[name]...)
}

func kubeInfo() *fakeBackend {
	return &fakeBackend{name: "b", info: driver.Info{
		BackendKind:  "fake",
		Capabilities: map[check.Capability]bool{check.CapabilityKube: true},
	}}
}

func passCheck(name string) fakeCheck {
	return fakeCheck{name: name, kind: "kube", run: func(context.Context, check.Input) check.Result {
		return check.Pass("ok")
	}}
}

func newRunner(b *fakeBackend, checks ...fakeCheck) (*recSink, *Runner) {
	sink := newSink()
	r := &Runner{
		Interval: 30 * time.Second,
		Timeout:  20 * time.Second,
		Backends: map[string]Backend{"b": b},
		Sink:     sink,
	}
	for _, c := range checks {
		r.Probes = append(r.Probes, probe.Probe{
			Backend: "b",
			Target:  check.Target{Name: "t", Kind: "kube"},
			Check:   c,
		})
	}
	return sink, r
}

func TestRunRecordsPassOnEveryRound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := kubeInfo()
		sink, r := newRunner(b, passCheck("c"))
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- r.Run(ctx) }()
		time.Sleep(65 * time.Second) // rounds at 0s, 30s, 60s
		cancel()
		synctest.Wait()
		if err := <-done; err != nil {
			t.Fatalf("Run returned %v", err)
		}
		if got := sink.results("b/t/c"); len(got) != 3 || got[0].Status != check.StatusPass {
			t.Fatalf("got %+v", got)
		}
		if up := sink.backendUp("b"); len(up) != 3 || !up[0] {
			t.Fatalf("got %v", up)
		}
	})
}

func TestDriverDownGivesSkippedNotFail(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := &fakeBackend{name: "b", err: errors.New("connection refused")}
		sink, r := newRunner(b, passCheck("c"))
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- r.Run(ctx) }()
		time.Sleep(time.Second)
		cancel()
		synctest.Wait()
		if err := <-done; err != nil {
			t.Fatalf("Run returned %v", err)
		}
		got := sink.results("b/t/c")
		if len(got) != 1 || got[0].Status != check.StatusSkipped || !strings.Contains(got[0].Message, "connection refused") {
			t.Fatalf("got %+v", got)
		}
		if up := sink.backendUp("b"); len(up) != 1 || up[0] {
			t.Fatalf("got %v", up)
		}
	})
}

func TestMissingCapabilityGivesUnsupportedWithoutRunning(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var ran atomic.Bool
		c := fakeCheck{name: "c", kind: "kube", requires: []check.Capability{check.CapabilityNode},
			run: func(context.Context, check.Input) check.Result { ran.Store(true); return check.Pass("ok") }}
		sink, r := newRunner(kubeInfo(), c)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- r.Run(ctx) }()
		time.Sleep(time.Second)
		cancel()
		synctest.Wait()
		if err := <-done; err != nil {
			t.Fatalf("Run returned %v", err)
		}
		if got := sink.results("b/t/c"); len(got) != 1 || got[0].Status != check.StatusUnsupported {
			t.Fatalf("got %+v", got)
		}
		if ran.Load() {
			t.Fatal("check ran")
		}
	})
}

func TestUnsupportedNamesFirstMissingCapabilityInRequiresOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := fakeCheck{name: "c", kind: "kube",
			requires: []check.Capability{check.CapabilityKube, check.CapabilityNode, check.CapabilityInventory},
			run:      func(context.Context, check.Input) check.Result { return check.Pass("ok") }}
		sink, r := newRunner(kubeInfo(), c)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- r.Run(ctx) }()
		time.Sleep(time.Second)
		cancel()
		synctest.Wait()
		if err := <-done; err != nil {
			t.Fatalf("Run returned %v", err)
		}
		got := sink.results("b/t/c")
		if len(got) != 1 || got[0].Message != "backend lacks capability node" {
			t.Fatalf("got %+v", got)
		}
	})
}

func TestHangingCheckFailsAtTimeoutAndIsNotRestarted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var starts atomic.Int32
		release := make(chan struct{})
		c := fakeCheck{name: "c", kind: "kube", run: func(context.Context, check.Input) check.Result {
			starts.Add(1)
			<-release
			return check.Pass("late") // ignores ctx on purpose
		}}
		sink, r := newRunner(kubeInfo(), c)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- r.Run(ctx) }()
		time.Sleep(65 * time.Second) // three rounds while the first run is still alive
		got := sink.results("b/t/c")
		if len(got) != 1 || got[0].Status != check.StatusFail || got[0].Message != "timed out after 20s" {
			t.Fatalf("got %+v", got)
		}
		if n := starts.Load(); n != 1 {
			t.Fatalf("started %d times", n)
		}
		close(release)
		cancel()
		synctest.Wait()
		if err := <-done; err != nil {
			t.Fatalf("Run returned %v", err)
		}
		if got := sink.results("b/t/c"); len(got) != 1 {
			t.Fatalf("late result was recorded: %+v", got)
		}
	})
}

func TestProbeRestartsOnceHungRunReturns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var starts atomic.Int32
		release := make(chan struct{})
		c := fakeCheck{name: "c", kind: "kube", run: func(context.Context, check.Input) check.Result {
			if starts.Add(1) == 1 {
				<-release
			}
			return check.Pass("ok")
		}}
		sink, r := newRunner(kubeInfo(), c)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- r.Run(ctx) }()
		time.Sleep(35 * time.Second) // timeout at 20s, round at 30s skipped
		close(release)
		synctest.Wait()
		time.Sleep(30 * time.Second) // round at 60s runs again
		cancel()
		synctest.Wait()
		if err := <-done; err != nil {
			t.Fatalf("Run returned %v", err)
		}
		got := sink.results("b/t/c")
		if len(got) != 2 || got[0].Status != check.StatusFail || got[1].Status != check.StatusPass {
			t.Fatalf("got %+v", got)
		}
		if n := starts.Load(); n != 2 {
			t.Fatalf("started %d times", n)
		}
	})
}

func TestPanickingCheckIsRecordedAsFail(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := fakeCheck{name: "c", kind: "kube", run: func(context.Context, check.Input) check.Result { panic("boom") }}
		sink, r := newRunner(kubeInfo(), c)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- r.Run(ctx) }()
		time.Sleep(time.Second)
		cancel()
		synctest.Wait()
		if err := <-done; err != nil {
			t.Fatalf("Run returned %v", err)
		}
		if got := sink.results("b/t/c"); len(got) != 1 || got[0].Status != check.StatusFail || got[0].Message != "panic: boom" {
			t.Fatalf("got %+v", got)
		}
	})
}

func TestCheckReceivesProbeInput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := kubeInfo()
		var got check.Input
		c := fakeCheck{name: "c", kind: "kube", run: func(_ context.Context, in check.Input) check.Result {
			got = in
			return check.Pass("ok")
		}}
		_, r := newRunner(b, c)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- r.Run(ctx) }()
		time.Sleep(time.Second)
		cancel()
		synctest.Wait()
		if err := <-done; err != nil {
			t.Fatalf("Run returned %v", err)
		}
		if got.ProbeID != "b/t/c" || got.Backend != check.Backend(b) || got.Target.Name != "t" {
			t.Fatalf("got %+v", got)
		}
	})
}

func TestSlowBackendDoesNotDelayOthers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		slow := &slowInfoBackend{fakeBackend: *kubeInfo()}
		slow.name = "slow"
		fast := kubeInfo()
		fast.name = "fast"
		sink := newSink()
		r := &Runner{
			Interval: 30 * time.Second,
			Timeout:  20 * time.Second,
			Backends: map[string]Backend{"slow": slow, "fast": fast},
			Sink:     sink,
		}
		for _, name := range []string{"slow", "fast"} {
			r.Probes = append(r.Probes, probe.Probe{Backend: name, Target: check.Target{Name: "t", Kind: "kube"}, Check: passCheck("c")})
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- r.Run(ctx) }()
		time.Sleep(time.Second)
		if got := sink.results("fast/t/c"); len(got) != 1 {
			t.Fatalf("fast backend not recorded while slow Info pending: %+v", got)
		}
		if got := sink.results("slow/t/c"); len(got) != 0 {
			t.Fatalf("slow backend recorded early: %+v", got)
		}
		cancel()
		synctest.Wait()
		if err := <-done; err != nil {
			t.Fatalf("Run returned %v", err)
		}
	})
}

type slowInfoBackend struct{ fakeBackend }

func (b *slowInfoBackend) Info(ctx context.Context) (driver.Info, error) {
	<-ctx.Done()
	return driver.Info{}, ctx.Err()
}

func TestUnknownBackendIsAnErrorBeforeAnyRound(t *testing.T) {
	b := kubeInfo()
	_, r := newRunner(b, passCheck("c"))
	r.Probes[0].Backend = "nope"
	if err := r.Run(t.Context()); err == nil || !strings.Contains(err.Error(), "nope") {
		t.Fatalf("got %v", err)
	}
	if b.calls.Load() != 0 {
		t.Fatal("a round started")
	}
}

func TestFailWhileDriverGoesDownGivesSkipped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := kubeInfo()
		c := fakeCheck{name: "c", kind: "kube", run: func(context.Context, check.Input) check.Result {
			b.setErr(errors.New("connection refused")) // the driver dies mid-check
			return check.Fail("endpoint: boom")
		}}
		sink, r := newRunner(b, c)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- r.Run(ctx) }()
		time.Sleep(time.Second)
		cancel()
		synctest.Wait()
		if err := <-done; err != nil {
			t.Fatalf("Run returned %v", err)
		}
		got := sink.results("b/t/c")
		if len(got) != 1 || got[0].Status != check.StatusSkipped ||
			!strings.Contains(got[0].Message, "connection refused") || !strings.Contains(got[0].Message, "endpoint: boom") {
			t.Fatalf("got %+v", got)
		}
	})
}

func TestFailWithHealthyDriverStaysFail(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := fakeCheck{name: "c", kind: "kube", run: func(context.Context, check.Input) check.Result {
			return check.Fail("endpoint: boom")
		}}
		sink, r := newRunner(kubeInfo(), c)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- r.Run(ctx) }()
		time.Sleep(time.Second)
		cancel()
		synctest.Wait()
		if err := <-done; err != nil {
			t.Fatalf("Run returned %v", err)
		}
		if got := sink.results("b/t/c"); len(got) != 1 || got[0].Status != check.StatusFail || got[0].Message != "endpoint: boom" {
			t.Fatalf("got %+v", got)
		}
	})
}

func TestHangingCheckWithDriverGoneGivesSkippedAtTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := kubeInfo()
		release := make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		defer unblock() // also on t.Fatalf, so the bubble can drain
		c := fakeCheck{name: "c", kind: "kube", run: func(context.Context, check.Input) check.Result {
			<-release
			return check.Pass("late")
		}}
		sink, r := newRunner(b, c)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- r.Run(ctx) }()
		time.Sleep(10 * time.Second)
		b.setErr(errors.New("connection refused"))
		time.Sleep(11 * time.Second) // timeout at 20s, next round at 30s
		got := sink.results("b/t/c")
		if len(got) != 1 || got[0].Status != check.StatusSkipped ||
			!strings.Contains(got[0].Message, "connection refused") || !strings.Contains(got[0].Message, "timed out after 20s") {
			t.Fatalf("got %+v", got)
		}
		unblock()
		cancel()
		synctest.Wait()
		if err := <-done; err != nil {
			t.Fatalf("Run returned %v", err)
		}
	})
}

// syncBuffer is a bytes.Buffer safe for the runner's concurrent log calls.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestResultIsLoggedOnlyWhenItChanges(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var n atomic.Int32
		c := fakeCheck{name: "c", kind: "kube", run: func(context.Context, check.Input) check.Result {
			if n.Add(1) <= 2 {
				return check.Fail("endpoint: boom")
			}
			return check.Pass("ok")
		}}
		_, r := newRunner(kubeInfo(), c)
		var buf syncBuffer
		r.Log = slog.New(slog.NewTextHandler(&buf, nil))
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- r.Run(ctx) }()
		time.Sleep(65 * time.Second) // rounds at 0s, 30s, 60s: fail, fail, pass
		cancel()
		synctest.Wait()
		if err := <-done; err != nil {
			t.Fatalf("Run returned %v", err)
		}
		lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
		if len(lines) != 2 {
			t.Fatalf("want 2 lines, got %d:\n%s", len(lines), buf.String())
		}
		for _, want := range []string{"level=WARN", "probe=b/t/c", "status=fail", `message="endpoint: boom"`, "duration="} {
			if !strings.Contains(lines[0], want) {
				t.Errorf("first line lacks %q: %s", want, lines[0])
			}
		}
		for _, want := range []string{"level=INFO", "probe=b/t/c", "status=pass", "message=ok"} {
			if !strings.Contains(lines[1], want) {
				t.Errorf("second line lacks %q: %s", want, lines[1])
			}
		}
	})
}
