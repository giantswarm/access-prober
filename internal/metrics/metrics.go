// Package metrics is the Prometheus implementation of runner.Sink.
package metrics

import (
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"github.com/giantswarm/access-prober/internal/check"
	"github.com/giantswarm/access-prober/internal/probe"
	"github.com/giantswarm/access-prober/internal/runner"
)

var _ runner.Sink = (*Sink)(nil)

const labelBackend = "backend"

var (
	probeLabels        = []string{labelBackend, "target", "target_kind", "target_source", "client_kind", "client_version", "check"}
	driverUpLabels     = []string{labelBackend}
	backendInfoLabels  = []string{labelBackend, "backend_kind", "driver_version", "component", "version"}
	backendStateLabels = []string{labelBackend, "state"}
)

// infoKey identifies one access_prober_backend_info series of a backend.
type infoKey struct {
	backendKind, driverVersion, component, version string
}

// Sink exposes probe results and backend info as Prometheus metrics. It is
// safe for concurrent use.
type Sink struct {
	status       *prometheus.GaugeVec
	duration     *prometheus.GaugeVec
	lastRun      *prometheus.GaugeVec
	observation  *prometheus.GaugeVec
	driverUp     *prometheus.GaugeVec
	backendInfo  *prometheus.GaugeVec
	backendState *prometheus.GaugeVec

	mu           sync.RWMutex                      // writers Lock, Collect RLocks
	observations map[[7]string]map[string]struct{} // probe labels -> observation names exported
	infos        map[string]map[infoKey]struct{}   // backend -> info series exported
}

// New creates a Sink and registers its collectors on reg.
func New(reg prometheus.Registerer) *Sink {
	s := &Sink{
		status: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "access_prober_check_status",
			Help: "Current status of a probe: 1 for the current status, 0 for the others.",
		}, append(append([]string{}, probeLabels...), "status")),
		duration: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "access_prober_check_duration_seconds",
			Help: "Duration of the last run of a probe.",
		}, probeLabels),
		lastRun: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "access_prober_check_last_run_timestamp_seconds",
			Help: "Unix time of the last recorded result of a probe.",
		}, probeLabels),
		observation: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "access_prober_check_observation",
			Help: "Named numeric observation reported by the last run of a probe.",
		}, append(append([]string{}, probeLabels...), "name")),
		driverUp: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "access_prober_driver_up",
			Help: "Whether the driver of a backend answered its last info call.",
		}, driverUpLabels),
		backendInfo: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "access_prober_backend_info",
			Help: "Versions of the server components of a backend.",
		}, backendInfoLabels),
		backendState: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "access_prober_backend_state",
			Help: "State of the driver's own session with the backend: 1 for the current state, 0 for the others.",
		}, backendStateLabels),
		observations: map[[7]string]map[string]struct{}{},
		infos:        map[string]map[infoKey]struct{}{},
	}
	reg.MustRegister(collector{s})
	return s
}

// RecordResult records the outcome of one probe run.
func (s *Sink) RecordResult(p probe.Probe, r check.Result, d time.Duration) {
	labels := [7]string{p.Backend, p.Target.Name, p.Target.Kind, p.Target.Source,
		p.Target.ClientKind, p.Target.ClientVersion, p.Check.Name()}
	now := float64(time.Now().UnixNano()) / 1e9

	s.mu.Lock()
	defer s.mu.Unlock()

	for _, st := range check.Statuses() {
		v := 0.0
		if st == r.Status {
			v = 1
		}
		s.status.WithLabelValues(append(labels[:], string(st))...).Set(v)
	}
	s.duration.WithLabelValues(labels[:]...).Set(d.Seconds())
	s.lastRun.WithLabelValues(labels[:]...).Set(now)

	old := s.observations[labels]
	cur := make(map[string]struct{}, len(r.Observations))
	for name, v := range r.Observations {
		s.observation.WithLabelValues(append(labels[:], name)...).Set(v)
		cur[name] = struct{}{}
	}
	for name := range old {
		if _, ok := cur[name]; !ok {
			s.observation.DeleteLabelValues(append(labels[:], name)...)
		}
	}
	if len(cur) == 0 {
		delete(s.observations, labels)
	} else {
		s.observations[labels] = cur
	}
}

// RecordBackend records whether a backend's driver is up, the state of its
// session with the backend and, when it is up, the versions it reported. A
// down backend keeps its last info series and its state is unknown.
func (s *Sink) RecordBackend(backend string, info check.BackendInfo, up bool) {
	s.mu.Lock()
	defer s.mu.Unlock()

	state := info.State
	if !up || state == "" {
		state = check.BackendUnknown
	}
	for _, st := range check.BackendStates() {
		v := 0.0
		if st == state {
			v = 1
		}
		s.backendState.WithLabelValues(backend, string(st)).Set(v)
	}

	if !up {
		s.driverUp.WithLabelValues(backend).Set(0)
		return
	}
	s.driverUp.WithLabelValues(backend).Set(1)

	cur := make(map[infoKey]struct{}, len(info.Versions))
	for _, cv := range info.Versions {
		k := infoKey{info.BackendKind, info.DriverVersion, cv.Component, cv.Version}
		s.backendInfo.WithLabelValues(backend, k.backendKind, k.driverVersion, k.component, k.version).Set(1)
		cur[k] = struct{}{}
	}
	for k := range s.infos[backend] {
		if _, ok := cur[k]; !ok {
			s.backendInfo.DeleteLabelValues(backend, k.backendKind, k.driverVersion, k.component, k.version)
		}
	}
	s.infos[backend] = cur
}

// collector exposes all of a Sink's vecs as one prometheus.Collector. Collect
// holds the read lock and snapshots every value into const metrics before
// releasing it, so a scrape never sees a half-applied update (a vec's own
// metrics are live objects, read only after Collect returns).
type collector struct{ s *Sink }

type namedVec struct {
	vec    *prometheus.GaugeVec
	labels []string // variable label names, in declaration order
}

func (c collector) vecs() []namedVec {
	s := c.s
	withStatus := append(append([]string{}, probeLabels...), "status")
	withName := append(append([]string{}, probeLabels...), "name")
	return []namedVec{
		{s.status, withStatus},
		{s.duration, probeLabels},
		{s.lastRun, probeLabels},
		{s.observation, withName},
		{s.driverUp, driverUpLabels},
		{s.backendInfo, backendInfoLabels},
		{s.backendState, backendStateLabels},
	}
}

func (c collector) Describe(ch chan<- *prometheus.Desc) {
	for _, v := range c.vecs() {
		v.vec.Describe(ch)
	}
}

func (c collector) Collect(ch chan<- prometheus.Metric) {
	var snapshot []prometheus.Metric
	c.s.mu.RLock()
	for _, v := range c.vecs() {
		live := make(chan prometheus.Metric)
		go func() {
			v.vec.Collect(live)
			close(live)
		}()
		for m := range live {
			var d dto.Metric
			if err := m.Write(&d); err != nil {
				snapshot = append(snapshot, prometheus.NewInvalidMetric(m.Desc(), err))
				continue
			}
			byName := map[string]string{}
			for _, lp := range d.GetLabel() {
				byName[lp.GetName()] = lp.GetValue()
			}
			values := make([]string, len(v.labels))
			for i, n := range v.labels {
				values[i] = byName[n]
			}
			snapshot = append(snapshot, prometheus.MustNewConstMetric(m.Desc(), prometheus.GaugeValue, d.GetGauge().GetValue(), values...))
		}
	}
	c.s.mu.RUnlock()
	for _, m := range snapshot {
		ch <- m
	}
}
