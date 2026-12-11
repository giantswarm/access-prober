# access-prober

access-prober runs backend-neutral access checks against Kubernetes targets and exports the results as Prometheus metrics. Every access to a target goes from the prober core through a separate driver process, so the core never holds backend credentials. It ships one check (`kube-api`) and two drivers: the reference driver `driver-direct` and `driver-teleport`.

The design document is `access-e2e-testing-planning/2026-11-25-access-e2e-testing-design.md` (in the planning repository, next to this one).

## Develop

```
make test              # unit tests
make test-integration  # tests that need a Kubernetes API (envtest), including the end-to-end loop
make demo              # kind cluster + driver-direct + prober; needs kind, kubectl and Docker
make demo-teleport     # driver-teleport + prober against the test Teleport cluster; see below
make build             # the prober, from the repository root, as ./access-prober
make build-binaries    # the prober and both drivers into bin/
make test-driver-teleport  # the Teleport driver's tests only
make lint              # buf lint on the driver contract, then golangci-lint, including the import rule below
```

## `driver-direct` is not for deployment

`driver-direct` is a thin proxy: whoever can use it gets the full rights of the kubeconfig it was given, like `kubectl proxy`. Keep it on loopback and use it only with throwaway clusters. It is a reference driver and a test double, not something to deploy.

The proxy requires a random bearer token, generated at each start and handed to the core over gRPC. This raises the bar against other local processes and web pages, but it is not a security boundary: anything that can reach the gRPC port can ask for the token. Keep it for loopback and throwaway clusters only.

## What a target needs for `kube-api`

- The namespace the check writes to must already exist. It is `access-prober` unless the target's `params.namespace` names another.
- The identity the check runs as needs `create`, `get`, `update` and `delete` on ConfigMaps in that namespace.
- `params.expectUser` optionally pins the username the target must report for that identity. A passing probe's message is `ok as <username>`, the user the API saw; put that value in `params.expectUser`.
- The check's requests carry the user agent `access-prober/kube-api`, so they can be told apart in the target's audit log.
- The config's optional top-level `instance` (lowercase letters, digits and dashes) names this prober installation. It is hashed into the probe object's name (`probe-<10 hex>`), so it is not visible in the name, but it keeps one installation's objects apart from another's on the same target. Without it, two probers that use the same backend and target names on one target overwrite each other's ConfigMap.

## Targets and their `ref`

A target has a `name`, which is used in metric labels and so must be lowercase letters, digits and dashes. Its `ref` is a free-form string the prober hands to the driver to identify the target; it defaults to the `name`. The ref may be anything the driver understands, for example a host name with dots such as `k.example.com`, while the name stays `k`.

## Demo notes

`make demo` needs ports 8080 (prober metrics), 9090 (driver gRPC) and 9091 (driver proxy) free.

The `kube-api` check needs Kubernetes 1.28 or newer, because it uses `SelfSubjectReview`. `make demo` therefore pins a kind node image (`kindest/node:v1.33.7`); set `KIND_NODE_IMAGE` to use another. An existing `access-prober-demo` cluster is reused as it is, so a stale one keeps its old Kubernetes version.

Ctrl-C stops the driver and the prober but leaves the kind cluster running. Remove it with:

```
kind delete cluster --name access-prober-demo
```

To see how a driver outage is reported, stop `bin/driver-direct` while the demo runs: the probe turns `skipped`, `access_prober_driver_up` goes to 0 and `access_prober_backend_state` reads `unknown`. Start the driver again (`bin/driver-direct --target demo=tmp/demo.kubeconfig`) and `pass` returns within a few seconds. Watch it with:

```
curl -s localhost:8080/metrics | grep -E '^access_prober_(check_status|driver_up|backend_state)'
```

## Run against the test Teleport cluster

`driver-teleport` implements the driver contract for Teleport. It runs `tbot` as a child process, serves each target through the same token-protected proxy as `driver-direct`, and reports the state of its own session with Teleport. A target's `ref` is its Kubernetes cluster name in Teleport.

`make demo-teleport` runs it from a laptop against `test.teleport.giantswarm.io`, together with the prober, and probes that cluster's own EKS cluster. Ctrl-C stops both.

### What it needs

- `tbot` on `PATH`. The first run, on 2026-12-09, used 17.7.30 against a server at 18.11.13; no other version has been tried.
- The Teleport side, declared in `giantswarm/teleport-fleet` under `kubernetes/envs/test/templates/`: the role and the bot `access-prober-dev`, the join token `bot-access-prober-dev`, and the namespace `access-prober` with its Role and RoleBinding on the test EKS cluster.
- The bot's keypair in the state directory, `~/.local/state/access-prober/teleport-test`. The join token carries its public key, so a new keypair means a change to the token in teleport-fleet.
- Ports 8080, 9090, 9091 and 9092 free on loopback.

To make a new keypair, create the state directory and `storage/` inside it with mode `0700` first, because `tbot keypair create` does not create them:

```
install -d -m 700 "$HOME/.local/state/access-prober" "$HOME/.local/state/access-prober/teleport-test" "$HOME/.local/state/access-prober/teleport-test/storage"
tbot keypair create --proxy-server test.teleport.giantswarm.io:443 --storage "file://$HOME/.local/state/access-prober/teleport-test/storage"
```

### The state directory

It holds the bot's private key, its current identity and one kubeconfig per target, so it is a credential. Keep it out of the repository, do not copy it, and leave its mode at `0700`: the driver refuses to start if group or others can read it. `make demo-teleport` never creates or changes it.

### What the driver refuses and enforces

- It listens on loopback only. Its endpoints have no TLS yet.
- It accepts the join methods `bound_keypair` and `kubernetes` only. `--join-token` is the name of the join token, never a secret.
- It does not start while something answers on the `tbot` diagnostics address (9092): an earlier `tbot` may still be running.
- It removes the kubeconfigs of an earlier run at every start, so a changed target list never reuses old credentials.
- `tbot` stops with the driver, also when the driver is killed or its terminal is closed.

### What to expect

- **Start:** the first probe fails with `no kubeconfig yet`. `tbot` needs about 10 seconds to join and write the kubeconfig, so with the 30-second interval the second probe passes. The state reads `unknown` until then.
- **Passing:** the probe's message is `ok as bot-access-prober-dev`, and `access_prober_backend_info` shows the proxy's version as component `proxy`.
- **`tbot` restarts:** the supervisor starts it again after one second. The state reads `rejected` for one round, until the new `tbot` reports healthy. The probe keeps passing on the kubeconfig it already has.
- **A target that is not registered in Teleport:** only that probe fails. For about 36 seconds its message is `no kubeconfig yet`, while `tbot` retries five times; then it carries `tbot`'s reason, such as `kubernetes cluster "does-not-exist" not found`. Other targets pass and the state stays `healthy`.
- **The driver is gone:** probes read `skipped` and `access_prober_driver_up` is 0.

- **The bot is locked or otherwise refused:** the probe fails at its next round. The state turns `rejected` only after `tbot`'s next renewal has failed, which took 3.5 minutes in the first drill; until then a failing probe stands beside a `healthy` state. Probes never read `skipped`. When the refusal ends, the probe passes again within a round and the state follows within about two minutes, with no restart.

- **The network is gone:** the state turns `unreachable` within about 20 seconds and the probe fails at its next round. Probes never read `skipped`. When the network returns, the probe passes within a round. While `tbot` recovers, the state reads `unknown` with the message `recovering after an outage`, for at most two minutes after the proxy answers again; then it is `healthy`, or `rejected` if the session is still refused. In the first drill, before this rule existed, the state read `rejected` for a minute at that point although nothing was refused; the rule has tests but has not been seen in a real outage yet.

Not tried yet: suspending the laptop for longer than the 20-minute credential lifetime. The driver is built to recover from it on its own, but that has not been seen.

### Removing it

Revert the four `access-prober-dev` files in teleport-fleet and delete the state directory.

## When a probe is not passing

The prober logs a line with the probe, its status and the check's message whenever a probe's result changes, so the reason is in the prober's log. At startup it also logs how many probes it runs, and warns about every target that no check applies to.

## Reading results

`access_prober_backend_state` shows the state of the driver's own session with the backend, not of any target. It has four values: `healthy`, `unreachable`, `rejected` and `unknown`. It reads `unknown` when the driver sent no state or did not answer. A state that is not `healthy` does not skip any check: checks still run and report their own result.

`skipped` means the prober could not tell, because its own driver did not answer. It is never a pass. A `skipped` that starts when the backend version changes deserves a look.

## Writing a driver

The contract a driver implements is `proto/accessprober/driver/v1/driver.proto`; its comments are the list of what a driver must do.

## Rule: the core imports no backend code

Everything in the repository root (the prober's `main` package) and under `internal/` must not import anything under `drivers/` or any backend library. The `depguard` rule in `.golangci.yaml` enforces this, and also forbids `k8s.io/client-go/tools/clientcmd` in the core: targets are reached through a driver, never by loading a kubeconfig.
