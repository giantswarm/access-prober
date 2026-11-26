# access-prober

access-prober runs backend-neutral access checks against Kubernetes targets and exports the results as Prometheus metrics. Every access to a target goes from the prober core through a separate driver process, so the core never holds backend credentials. This first version ships one check (`kube-api`) and one reference driver (`driver-direct`).

The design document is `access-e2e-testing-planning/2026-11-25-access-e2e-testing-design.md` (in the planning repository, next to this one).

## Develop

```
make test              # unit tests
make test-integration  # tests that need a Kubernetes API (envtest), including the end-to-end loop
make demo              # kind cluster + driver-direct + prober; needs kind, kubectl and Docker
make lint              # golangci-lint, including the import rule below
```

## `driver-direct` is not for deployment

`driver-direct` is an unauthenticated proxy: anyone who can reach its HTTP port gets the full rights of the kubeconfig it was given, like `kubectl proxy`. Keep it on loopback and use it only with throwaway clusters. It is a reference driver and a test double, not something to deploy.

## What a target needs for `kube-api`

- The namespace the check writes to must already exist. It is `access-prober` unless the target's `params.namespace` names another.
- The identity the check runs as needs `create`, `get`, `update` and `delete` on ConfigMaps in that namespace.
- `params.expectUser` optionally pins the username the target must report for that identity.

## Demo notes

`make demo` needs ports 8080 (prober metrics), 9090 (driver gRPC) and 9091 (driver proxy) free.

The `kube-api` check needs Kubernetes 1.28 or newer, because it uses `SelfSubjectReview`. `make demo` therefore pins a kind node image (`kindest/node:v1.33.7`); set `KIND_NODE_IMAGE` to use another. An existing `access-prober-demo` cluster is reused as it is, so a stale one keeps its old Kubernetes version.

Ctrl-C stops the driver and the prober but leaves the kind cluster running. Remove it with:

```
kind delete cluster --name access-prober-demo
```

To see how a driver outage is reported, stop `bin/driver-direct` while the demo runs: the probe turns `skipped` and `access_prober_driver_up` goes to 0. Start the driver again (`bin/driver-direct --target demo=tmp/demo.kubeconfig`) and `pass` returns within a few seconds. Watch it with:

```
curl -s localhost:8080/metrics | grep -E '^access_prober_(check_status|driver_up)'
```

## When a probe is not passing

The prober logs a line with the probe, its status and the check's message whenever a probe's result changes, so the reason is in the prober's log. At startup it also logs how many probes it runs, and warns about every target that no check applies to.

## Rule: the core imports no backend code

`cmd/prober` and everything under `internal/` must not import anything under `drivers/` or any backend library. The `depguard` rule in `.golangci.yaml` enforces this.
