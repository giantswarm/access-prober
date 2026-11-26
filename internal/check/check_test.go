package check_test

import (
	"context"
	"testing"

	"github.com/giantswarm/access-prober/internal/check"
)

type fakeCheck struct{ name string }

func (f fakeCheck) Name() string                                  { return f.name }
func (f fakeCheck) TargetKind() string                            { return "kube" }
func (f fakeCheck) Requires() []check.Capability                  { return nil }
func (f fakeCheck) Run(context.Context, check.Input) check.Result { return check.Pass("ok") }

func names(cs []check.Check) []string {
	out := make([]string, 0, len(cs))
	for _, c := range cs {
		out = append(out, c.Name())
	}
	return out
}

func TestRegistryReturnsChecksSortedByName(t *testing.T) {
	r := check.NewRegistry()
	r.Register(fakeCheck{name: "b"})
	r.Register(fakeCheck{name: "a"})
	got := r.All()
	if len(got) != 2 || got[0].Name() != "a" || got[1].Name() != "b" {
		t.Fatalf("got %v", names(got))
	}
	if _, ok := r.Get("a"); !ok {
		t.Fatal("a not found")
	}
	if _, ok := r.Get("zzz"); ok {
		t.Fatal("zzz found")
	}
}

func TestRegisterPanicsOnDuplicate(t *testing.T) {
	r := check.NewRegistry()
	r.Register(fakeCheck{name: "a"})
	defer func() {
		if recover() == nil {
			t.Fatal("no panic")
		}
	}()
	r.Register(fakeCheck{name: "a"})
}

func TestResultHelpers(t *testing.T) {
	if r := check.Fail("write: %s", "denied"); r.Status != check.StatusFail || r.Message != "write: denied" {
		t.Fatalf("got %+v", r)
	}
	if got := check.Statuses(); len(got) != 4 || got[0] != check.StatusPass || got[3] != check.StatusSkipped {
		t.Fatalf("got %v", got)
	}
}
