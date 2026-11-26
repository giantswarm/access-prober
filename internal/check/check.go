// Package check defines the backend-neutral access check model and its registry.
package check

import (
	"context"
	"fmt"
	"sort"

	"k8s.io/client-go/rest"
)

// Status is the outcome of a check run.
type Status string

const (
	StatusPass        Status = "pass"
	StatusFail        Status = "fail"
	StatusUnsupported Status = "unsupported"
	StatusSkipped     Status = "skipped"
)

// Statuses returns every status, in declaration order.
func Statuses() []Status {
	return []Status{StatusPass, StatusFail, StatusUnsupported, StatusSkipped}
}

// Capability is something a backend may or may not offer a check.
type Capability string

const (
	CapabilityKube         Capability = "kube"
	CapabilityNode         Capability = "node"
	CapabilityCredentials  Capability = "credentials"
	CapabilityInventory    Capability = "inventory"
	CapabilityRegistration Capability = "registration"
)

// Result is what a check run reports.
type Result struct {
	Status       Status
	Message      string
	Observations map[string]float64
}

// Pass returns a passing result.
func Pass(msg string) Result {
	return Result{Status: StatusPass, Message: msg}
}

// Fail returns a failing result with a formatted message.
func Fail(format string, args ...any) Result {
	return Result{Status: StatusFail, Message: fmt.Sprintf(format, args...)}
}

// Skipped returns a skipped result with a formatted message.
func Skipped(format string, args ...any) Result {
	return Result{Status: StatusSkipped, Message: fmt.Sprintf(format, args...)}
}

// Unsupported returns an unsupported result with a formatted message.
func Unsupported(format string, args ...any) Result {
	return Result{Status: StatusUnsupported, Message: fmt.Sprintf(format, args...)}
}

// Target describes what a check runs against.
type Target struct {
	Name          string
	Kind          string // "kube" or "node"
	Source        string // "existing" or "managed"
	ClientKind    string
	ClientVersion string
	Params        map[string]string
}

// Backend is everything a check may ask of a driver.
type Backend interface {
	Name() string
	KubeEndpoint(ctx context.Context, target string) (*rest.Config, error)
}

// Input is handed to a check on each run.
type Input struct {
	ProbeID string
	Backend Backend
	Target  Target
}

// Check is one backend-neutral access check.
type Check interface {
	Name() string
	TargetKind() string
	Requires() []Capability
	Run(ctx context.Context, in Input) Result
}

// Registry holds checks by name.
type Registry struct {
	checks map[string]Check
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry {
	return &Registry{checks: map[string]Check{}}
}

// Register adds a check. It panics if the name is already registered.
func (r *Registry) Register(c Check) {
	if _, ok := r.checks[c.Name()]; ok {
		panic(fmt.Sprintf("check %q registered twice", c.Name()))
	}
	r.checks[c.Name()] = c
}

// Get returns the check with the given name.
func (r *Registry) Get(name string) (Check, bool) {
	c, ok := r.checks[name]
	return c, ok
}

// All returns every check, sorted by name.
func (r *Registry) All() []Check {
	out := make([]Check, 0, len(r.checks))
	for _, c := range r.checks {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name() < out[j].Name() })
	return out
}
