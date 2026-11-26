package metrics_test

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/giantswarm/access-prober/internal/check"
	"github.com/giantswarm/access-prober/internal/driver"
	"github.com/giantswarm/access-prober/internal/metrics"
	"github.com/giantswarm/access-prober/internal/probe"
)

type named string

func (n named) Name() string                                  { return string(n) }
func (n named) TargetKind() string                            { return "kube" }
func (n named) Requires() []check.Capability                  { return nil }
func (n named) Run(context.Context, check.Input) check.Result { return check.Pass("") }

func TestStatusIsAStateSetAndFlipsCleanly(t *testing.T) {
	reg := prometheus.NewRegistry()
	s := metrics.New(reg)
	p := probe.Probe{Backend: "b", Check: named("kube-api"), Target: check.Target{
		Name: "t", Kind: "kube", Source: "existing", ClientKind: "kube-agent", ClientVersion: "18.11.13"}}

	s.RecordResult(p, check.Pass("ok"), 2*time.Second)
	s.RecordResult(p, check.Fail("write: denied"), time.Second)

	want := `
# HELP access_prober_check_status Current status of a probe: 1 for the current status, 0 for the others.
# TYPE access_prober_check_status gauge
access_prober_check_status{backend="b",check="kube-api",client_kind="kube-agent",client_version="18.11.13",status="fail",target="t",target_kind="kube",target_source="existing"} 1
access_prober_check_status{backend="b",check="kube-api",client_kind="kube-agent",client_version="18.11.13",status="pass",target="t",target_kind="kube",target_source="existing"} 0
access_prober_check_status{backend="b",check="kube-api",client_kind="kube-agent",client_version="18.11.13",status="skipped",target="t",target_kind="kube",target_source="existing"} 0
access_prober_check_status{backend="b",check="kube-api",client_kind="kube-agent",client_version="18.11.13",status="unsupported",target="t",target_kind="kube",target_source="existing"} 0
`
	if err := testutil.GatherAndCompare(reg, strings.NewReader(want), "access_prober_check_status"); err != nil {
		t.Fatal(err)
	}
}

func TestObservationsAndDuration(t *testing.T) {
	reg := prometheus.NewRegistry()
	s := metrics.New(reg)
	p := probe.Probe{Backend: "b", Check: named("kube-api"), Target: check.Target{Name: "t", Kind: "kube", Source: "existing"}}
	r := check.Pass("ok")
	r.Observations = map[string]float64{"roundtrip_seconds": 0.25}
	s.RecordResult(p, r, 2*time.Second)
	if n := testutil.CollectAndCount(reg, "access_prober_check_observation"); n != 1 {
		t.Fatalf("got %d", n)
	}
	if n := testutil.CollectAndCount(reg, "access_prober_check_duration_seconds"); n != 1 {
		t.Fatalf("got %d", n)
	}
	if n := testutil.CollectAndCount(reg, "access_prober_check_last_run_timestamp_seconds"); n != 1 {
		t.Fatalf("got %d", n)
	}
}

func TestStaleObservationsAreRemoved(t *testing.T) {
	reg := prometheus.NewRegistry()
	s := metrics.New(reg)
	p := probe.Probe{Backend: "b", Check: named("kube-api"), Target: check.Target{Name: "t", Kind: "kube", Source: "existing"}}
	r := check.Pass("ok")
	r.Observations = map[string]float64{"a": 1, "b": 2}
	s.RecordResult(p, r, time.Second)
	r.Observations = map[string]float64{"a": 3}
	s.RecordResult(p, r, time.Second)
	s.RecordResult(p, check.Pass("ok"), time.Second) // no observations at all

	if n := testutil.CollectAndCount(reg, "access_prober_check_observation"); n != 0 {
		t.Fatalf("got %d series, want 0", n)
	}

	r.Observations = map[string]float64{"a": 3, "b": 2}
	s.RecordResult(p, r, time.Second)
	r.Observations = map[string]float64{"a": 3}
	s.RecordResult(p, r, time.Second)
	want := `
# HELP access_prober_check_observation Named numeric observation reported by the last run of a probe.
# TYPE access_prober_check_observation gauge
access_prober_check_observation{backend="b",check="kube-api",client_kind="",client_version="",name="a",target="t",target_kind="kube",target_source="existing"} 3
`
	if err := testutil.GatherAndCompare(reg, strings.NewReader(want), "access_prober_check_observation"); err != nil {
		t.Fatal(err)
	}
}

func TestBackendInfoReplacesOldVersions(t *testing.T) {
	reg := prometheus.NewRegistry()
	s := metrics.New(reg)
	s.RecordBackend("b", driver.Info{BackendKind: "direct", DriverVersion: "0.1.0", Versions: map[string]string{"auth": "18.11.13"}}, true)
	s.RecordBackend("b", driver.Info{BackendKind: "direct", DriverVersion: "0.1.0", Versions: map[string]string{"auth": "18.12.0"}}, true)
	s.RecordBackend("b", driver.Info{}, false) // down: info stays, up drops

	want := `
# HELP access_prober_backend_info Versions of the server components of a backend.
# TYPE access_prober_backend_info gauge
access_prober_backend_info{backend="b",backend_kind="direct",component="auth",driver_version="0.1.0",version="18.12.0"} 1
# HELP access_prober_driver_up Whether the driver of a backend answered its last info call.
# TYPE access_prober_driver_up gauge
access_prober_driver_up{backend="b"} 0
`
	if err := testutil.GatherAndCompare(reg, strings.NewReader(want),
		"access_prober_backend_info", "access_prober_driver_up"); err != nil {
		t.Fatal(err)
	}
}

func TestBackendInfoDropsRemovedComponents(t *testing.T) {
	reg := prometheus.NewRegistry()
	s := metrics.New(reg)
	s.RecordBackend("b", driver.Info{BackendKind: "direct", DriverVersion: "1", Versions: map[string]string{"auth": "1", "proxy": "1"}}, true)
	s.RecordBackend("b", driver.Info{BackendKind: "direct", DriverVersion: "1", Versions: map[string]string{"auth": "1"}}, true)
	s.RecordBackend("other", driver.Info{BackendKind: "direct", DriverVersion: "1", Versions: map[string]string{"auth": "2"}}, true)
	if n := testutil.CollectAndCount(reg, "access_prober_backend_info"); n != 2 {
		t.Fatalf("got %d series, want 2", n)
	}
}

func TestConcurrentRecording(t *testing.T) {
	reg := prometheus.NewRegistry()
	s := metrics.New(reg)
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p := probe.Probe{Backend: "b", Check: named("kube-api"), Target: check.Target{Name: "t", Kind: "kube", Source: "existing"}}
			for j := range 200 {
				r := check.Pass("ok")
				if j%2 == 0 {
					r = check.Fail("x")
				}
				r.Observations = map[string]float64{"o": float64(j)}
				if j%3 == 0 {
					r.Observations = nil
				}
				s.RecordResult(p, r, time.Millisecond)
				s.RecordBackend("b", driver.Info{BackendKind: "direct", DriverVersion: "1", Versions: map[string]string{"auth": string(rune('a' + (i+j)%3))}}, j%5 != 0)
			}
		}()
	}
	wg.Wait()
	if n := testutil.CollectAndCount(reg, "access_prober_check_status"); n != 4 {
		t.Fatalf("got %d status series, want 4", n)
	}
	if n := testutil.CollectAndCount(reg, "access_prober_backend_info"); n != 1 {
		t.Fatalf("got %d info series, want 1", n)
	}
}

func TestScrapeNeverSeesHalfAppliedStatusFlip(t *testing.T) {
	reg := prometheus.NewRegistry()
	s := metrics.New(reg)
	p := probe.Probe{Backend: "b", Check: named("kube-api"), Target: check.Target{Name: "t", Kind: "kube", Source: "existing"}}
	s.RecordResult(p, check.Pass("ok"), time.Second)

	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 20000; i++ {
			if i%2 == 0 {
				s.RecordResult(p, check.Fail("x"), time.Second)
			} else {
				s.RecordResult(p, check.Pass("ok"), time.Second)
			}
		}
		close(stop)
	}()
	for {
		select {
		case <-stop:
			<-done
			return
		default:
		}
		mfs, err := reg.Gather()
		if err != nil {
			t.Fatal(err)
		}
		for _, mf := range mfs {
			if mf.GetName() != "access_prober_check_status" {
				continue
			}
			ones, zeros := 0, 0
			for _, m := range mf.GetMetric() {
				switch m.GetGauge().GetValue() {
				case 1:
					ones++
				case 0:
					zeros++
				}
			}
			if ones != 1 || zeros != 3 {
				t.Fatalf("half-applied flip: %d series at 1, %d at 0", ones, zeros)
			}
		}
	}
}

func TestScrapeNeverSeesHalfAppliedInfoSwap(t *testing.T) {
	reg := prometheus.NewRegistry()
	s := metrics.New(reg)
	rec := func(v string) {
		s.RecordBackend("b", driver.Info{BackendKind: "direct", DriverVersion: "1", Versions: map[string]string{"auth": v}}, true)
	}
	rec("a")

	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 20000; i++ {
			if i%2 == 0 {
				rec("b")
			} else {
				rec("a")
			}
		}
		close(stop)
	}()
	for {
		select {
		case <-stop:
			<-done
			return
		default:
		}
		mfs, err := reg.Gather()
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, mf := range mfs {
			if mf.GetName() == "access_prober_backend_info" {
				n = len(mf.GetMetric())
			}
		}
		if n != 1 {
			t.Fatalf("half-applied swap: %d info series", n)
		}
	}
}
