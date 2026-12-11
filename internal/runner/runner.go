// Package runner schedules the probes: it asks each backend's driver for its
// info, runs every check on an interval with a timeout, and hands each result
// to a sink.
package runner

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/giantswarm/access-prober/internal/check"
	"github.com/giantswarm/access-prober/internal/probe"
)

// Backend is a check.Backend that can also describe itself.
type Backend interface {
	check.Backend
	Info(ctx context.Context) (check.BackendInfo, error)
}

// Sink receives everything the runner observes. The runner calls it from
// several goroutines, so implementations must be safe for concurrent use.
type Sink interface {
	RecordBackend(backend string, info check.BackendInfo, up bool)
	RecordResult(p probe.Probe, r check.Result, duration time.Duration)
}

// Runner runs probes against backends.
type Runner struct {
	// Instance, when set, prefixes the ProbeID the checks receive so two
	// installations probing one target do not share objects. It does not
	// change probe.Probe.ID(), metric labels or logs.
	Instance string
	Interval time.Duration
	Timeout  time.Duration
	Backends map[string]Backend // by backend name
	Probes   []probe.Probe
	Sink     Sink
	Log      *slog.Logger // nil discards
}

// recorder hands results to the sink and logs every change of a probe's
// result and of a backend's state. One recorder lives for one Run.
type recorder struct {
	sink Sink
	log  *slog.Logger

	mu    sync.Mutex // serialises recording, so sink and log see the same order
	last  map[string]check.Result
	seq   map[string]uint64             // last recorded sequence number, by probe ID
	state map[string]check.BackendState // by backend name
}

// recordState logs a line for the first state a backend's driver reports and
// whenever it differs from the previous one. The state is informational: it
// never changes a probe's result.
func (rec *recorder) recordState(backend string, info check.BackendInfo) {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	prev, seen := rec.state[backend]
	rec.state[backend] = info.State
	if seen && prev == info.State {
		return
	}
	level := slog.LevelInfo
	if info.State != check.BackendHealthy {
		level = slog.LevelWarn
	}
	rec.log.Log(context.Background(), level, "backend state changed",
		"backend", backend, "state", info.State, "message", info.StateMessage)
}

// forgetState drops the remembered state of a backend, so the next state its
// driver reports is logged as a first observation.
func (rec *recorder) forgetState(backend string) {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	delete(rec.state, backend)
}

// normaliseState returns state, or check.BackendUnknown when state is not one
// of check.BackendStates.
func normaliseState(state check.BackendState) check.BackendState {
	if slices.Contains(check.BackendStates(), state) {
		return state
	}
	return check.BackendUnknown
}

// record hands res to the sink. seq is the sequence number the round took for
// this result; a result older than the last one recorded for the probe is
// dropped, so a slow run cannot overwrite a newer result. It logs a line for
// the first result of a probe and whenever the status or message differs
// from the previous one.
func (rec *recorder) record(p probe.Probe, seq uint64, res check.Result, duration time.Duration) {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	id := p.ID()
	if seq < rec.seq[id] {
		rec.log.Debug("stale result dropped", "probe", id, "status", res.Status, "message", res.Message)
		return
	}
	rec.seq[id] = seq
	rec.sink.RecordResult(p, res, duration)

	prev, seen := rec.last[id]
	rec.last[id] = res
	if seen && prev.Status == res.Status && prev.Message == res.Message {
		return
	}
	level := slog.LevelInfo
	if res.Status == check.StatusFail || res.Status == check.StatusSkipped {
		level = slog.LevelWarn
	}
	rec.log.Log(context.Background(), level, "probe result changed",
		"probe", id, "status", res.Status, "message", res.Message, "duration", duration)
}

// scheduled is a probe plus the flag that says its previous run is alive.
type scheduled struct {
	probe probe.Probe
	alive atomic.Bool
	seq   uint64 // last sequence number taken; only the backend's loop goroutine touches it
}

// next takes the probe's next sequence number. Numbers start at 1.
func (s *scheduled) next() uint64 {
	s.seq++
	return s.seq
}

// Run starts a round immediately and then one every Interval, until ctx is
// done. It returns an error, before starting any round, if a probe names a
// backend that is not in Backends. It does not wait for checks still running
// when ctx is done: their context is cancelled and their results discarded.
func (r *Runner) Run(ctx context.Context) error {
	log := r.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}

	byBackend := map[string][]*scheduled{}
	for _, p := range r.Probes {
		if _, ok := r.Backends[p.Backend]; !ok {
			return fmt.Errorf("probe %s: unknown backend %q", p.ID(), p.Backend)
		}
		byBackend[p.Backend] = append(byBackend[p.Backend], &scheduled{probe: p})
	}

	rec := &recorder{
		sink:  r.Sink,
		log:   log,
		last:  map[string]check.Result{},
		seq:   map[string]uint64{},
		state: map[string]check.BackendState{},
	}
	var wg sync.WaitGroup
	for name, b := range r.Backends {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r.loop(ctx, rec, name, b, byBackend[name])
		}()
	}
	wg.Wait()
	return nil
}

// loop runs rounds for one backend until ctx is done.
func (r *Runner) loop(ctx context.Context, rec *recorder, name string, b Backend, probes []*scheduled) {
	ticker := time.NewTicker(r.Interval)
	defer ticker.Stop()
	for {
		r.round(ctx, rec, name, b, probes)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// round runs one round for one backend. It waits for Info only; checks run on
// their own goroutines.
func (r *Runner) round(ctx context.Context, rec *recorder, name string, b Backend, probes []*scheduled) {
	infoCtx, cancel := context.WithTimeout(ctx, r.Timeout)
	info, err := b.Info(infoCtx)
	cancel()
	if ctx.Err() != nil {
		return
	}
	info.State = normaliseState(info.State)
	r.Sink.RecordBackend(name, info, err == nil)

	if err != nil {
		rec.forgetState(name)
		rec.log.Warn("driver unreachable", "backend", name, "error", err)
		for _, s := range probes {
			rec.record(s.probe, s.next(), check.Skipped("driver unreachable: %v", err), 0)
		}
		return
	}
	rec.recordState(name, info)

	for _, s := range probes {
		if missing, ok := firstMissing(info, s.probe.Check.Requires()); ok {
			rec.record(s.probe, s.next(), check.Unsupported("backend lacks capability %s", missing), 0)
			continue
		}
		if !s.alive.CompareAndSwap(false, true) {
			rec.log.Debug("previous run still alive, not starting", "probe", s.probe.ID())
			continue
		}
		go r.runProbe(ctx, rec, b, s, s.next())
	}
}

func firstMissing(info check.BackendInfo, caps []check.Capability) (check.Capability, bool) {
	for _, c := range caps {
		if !info.Supports(c) {
			return c, true
		}
	}
	return "", false
}

// runProbe runs one check with a timeout and records its result. The check
// runs on its own goroutine and keeps s.alive set until it returns, even if
// the timeout fires first. A fail is recorded only if the driver still
// answers Info afterwards; otherwise the driver went away during the run and
// the result is skipped. seq is the sequence number the round took for this
// run; the recorder drops the result if a newer one was recorded meanwhile.
func (r *Runner) runProbe(ctx context.Context, rec *recorder, b Backend, s *scheduled, seq uint64) {
	runCtx, cancel := context.WithTimeout(ctx, r.Timeout)
	defer cancel()

	start := time.Now()
	done := make(chan check.Result, 1)
	go func() {
		defer s.alive.Store(false)
		done <- r.safeRun(runCtx, s.probe, b)
	}()

	var res check.Result
	select {
	case res = <-done:
	case <-runCtx.Done():
		if ctx.Err() != nil {
			return // shutting down: discard
		}
		res = check.Fail("timed out after %s", r.Timeout)
		rec.log.Warn("check timed out", "probe", s.probe.ID(), "timeout", r.Timeout)
	}
	if ctx.Err() != nil {
		return
	}
	duration := time.Since(start)
	if res.Status == check.StatusFail {
		res = r.recheckDriver(ctx, b, res)
		if ctx.Err() != nil {
			return
		}
	}
	rec.record(s.probe, seq, res, duration)
}

// recheckDriver asks the driver for Info once, on a context derived from the
// runner's ctx. If the driver does not answer, the failing result res is
// turned into a skipped one: a local disruption, not a failure of the target.
func (r *Runner) recheckDriver(ctx context.Context, b Backend, res check.Result) check.Result {
	infoCtx, cancel := context.WithTimeout(ctx, r.Timeout)
	defer cancel()
	if _, err := b.Info(infoCtx); err != nil {
		return check.Skipped("driver unreachable during run: %v (check said: %s)", err, res.Message)
	}
	return res
}

// safeRun runs the check and turns a panic into a failing result.
func (r *Runner) safeRun(ctx context.Context, p probe.Probe, b Backend) (res check.Result) {
	defer func() {
		if v := recover(); v != nil {
			res = check.Fail("panic: %v", v)
		}
	}()
	id := p.ID()
	if r.Instance != "" {
		id = r.Instance + "/" + id
	}
	return p.Check.Run(ctx, check.Input{ProbeID: id, Backend: b, Target: p.Target})
}
