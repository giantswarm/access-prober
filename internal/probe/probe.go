// Package probe expands a config and the registered checks into the flat list
// of probes the runner schedules.
package probe

import (
	"maps"
	"sort"

	"github.com/giantswarm/access-prober/internal/check"
	"github.com/giantswarm/access-prober/internal/config"
)

// Probe is one check run against one target of one backend.
type Probe struct {
	Backend string
	Target  check.Target
	Check   check.Check
}

// ID returns "<backend>/<target>/<check>".
func (p Probe) ID() string {
	return p.Backend + "/" + p.Target.Name + "/" + p.Check.Name()
}

// Expand returns one probe per backend, target and check whose TargetKind
// equals the target's kind, sorted by ID. A target without a Ref gets its Name
// as the ref, so an empty ref never reaches a driver.
func Expand(cfg config.Config, checks []check.Check) []Probe {
	var probes []Probe
	for _, b := range cfg.Backends {
		for _, t := range b.Targets {
			for _, c := range checks {
				if c.TargetKind() != t.Kind {
					continue
				}
				ref := t.Ref
				if ref == "" {
					ref = t.Name
				}
				probes = append(probes, Probe{
					Backend: b.Name,
					Target: check.Target{
						Name:          t.Name,
						Ref:           ref,
						Kind:          t.Kind,
						Source:        t.Source,
						ClientKind:    t.ClientKind,
						ClientVersion: t.ClientVersion,
						Params:        maps.Clone(t.Params),
					},
					Check: c,
				})
			}
		}
	}
	sort.SliceStable(probes, func(i, j int) bool { return probes[i].ID() < probes[j].ID() })
	return probes
}
