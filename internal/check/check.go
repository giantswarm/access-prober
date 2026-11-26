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

// BackendState is the state of a driver's own session with its backend.
type BackendState string

const (
	BackendHealthy     BackendState = "healthy"
	BackendUnreachable BackendState = "unreachable"
	BackendRejected    BackendState = "rejected"
	BackendUnknown     BackendState = "unknown"
)

// BackendStates returns every backend state, in declaration order.
func BackendStates() []BackendState {
	return []BackendState{BackendHealthy, BackendUnreachable, BackendRejected, BackendUnknown}
}

// ComponentVersion is one server component of a backend and a version of it.
type ComponentVersion struct{ Component, Version string }

// BackendInfo describes a driver and the backend behind it.
type BackendInfo struct {
	BackendKind   string
	DriverVersion string
	Versions      []ComponentVersion // sorted by component, then version; exact duplicates removed
	Capabilities  map[Capability]bool
	State         BackendState // never empty; BackendUnknown when the driver sent none
	StateMessage  string
}

// Supports reports whether every given capability is offered.
func (i BackendInfo) Supports(caps ...Capability) bool {
	for _, c := range caps {
		if !i.Capabilities[c] {
			return false
		}
	}
	return true
}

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
	Ref           string // the target as the backend's driver knows it
	Kind          string // "kube" or "node"
	Source        string // "existing" or "managed"
	ClientKind    string
	ClientVersion string
	Params        map[string]string
}

// Backend is everything a check may ask of a driver.
type Backend interface {
	Name() string
	// KubeEndpoint returns a client config reaching the API of the target
	// with the given ref.
	KubeEndpoint(ctx context.Context, ref string) (*rest.Config, error)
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
