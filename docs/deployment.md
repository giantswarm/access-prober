# Deploying access-prober

The Helm chart in `helm/access-prober` runs one pod on a host cluster: the prober, and for each backend a Teleport driver sidecar (`driver-<backend name>`, image `giantswarm/access-prober-driver-teleport`, which contains `tbot`). The prober talks to each driver over loopback. The driver joins a Teleport cluster as a bot with the `kubernetes` join method, using a ServiceAccount token of the pod, so the chart holds no secret and the pod needs no credential.

Everything that names the host cluster or the Teleport cluster is a value. The chart is released to `oci://gsoci.azurecr.io/charts/giantswarm/access-prober`, and both images carry the chart's version as their tag.

## Values

A complete values file for one host cluster and one Teleport cluster:

```yaml
instance: gazelle-cicdprod
ciliumNetworkPolicy:
  enabled: true          # set by the app platform where Cilium runs; set it yourself with Flux
backends:
- name: teleport-test    # the backend's name: a metric label, and the sidecar is driver-teleport-test
  kind: teleport         # the only kind
  teleport:
    proxyServer: test.teleport.giantswarm.io:443   # a DNS name, not an IP address
    join:
      method: kubernetes                     # the only method
      token: bot-access-prober-gazelle-cicdprod  # the name of the join token, not a secret
      audience: test.teleport.giantswarm.io  # the Teleport cluster's name
    credentialTTL: 20m                       # default 20m
    renewalInterval: 5m                      # default 5m, shorter than credentialTTL
  targets:
  - name: eks
    ref: test.teleport.giantswarm.io         # the Kubernetes cluster's name in Teleport
    kind: kube
    params:
      namespace: access-prober
      expectUser: bot-access-prober
```

- `instance` (required) names this installation; see [`instance`](#instance) below.
- `backends` (required, at least one): each backend gets its own driver sidecar, its own ServiceAccount token volume with its own `audience`, and its own loopback ports (backend number `i`, from 0, uses 9090+10i to 9092+10i). Unknown keys in a backend are rejected by the values schema.
- `targets` are copied unchanged into the prober's config; the README's [Targets and their `ref`](../README.md#targets-and-their-ref) and [What a target needs for `kube-api`](../README.md#what-a-target-needs-for-kube-api) say what they mean. A target's `ref` defaults to its `name`. The driver of a backend is started with one `--target` per distinct `ref` of its `kube` targets, so every backend needs at least one `kube` target.
- `interval` (30s) and `timeout` (20s) are the prober's.
- `monitoring.enabled` (true) renders a `PodMonitor` where the cluster has the `monitoring.coreos.com/v1` API; `monitoring.tenant` (`giantswarm`) is its `observability.giantswarm.io/tenant` label, see [Metrics in Grafana Cloud](#metrics-in-grafana-cloud).
- `ciliumNetworkPolicy.enabled` renders a `CiliumNetworkPolicy` where the cluster has the `cilium.io/v2` API: egress only to DNS and to each backend's proxy (by name, with `toFQDNs`, on the proxy's port), ingress only to the metrics port 8080 from inside the cluster. The prober needs no access to the host cluster's API, and the pod mounts no API token.
- `image`, `drivers.teleport.image` and `registry.domain` default to the images of the chart's own version; `resources` and `drivers.teleport.resources` set the requests and limits. The chart's README (`helm/access-prober/README.md`) lists every value.

The render fails, naming the value, when `instance` or `backends` is empty, when a backend's `kind` is not `teleport`, or when a backend has no `kube` target.

The values schema rejects, before anything is installed, the values the prober or the driver would refuse at startup: an `instance`, backend `name` or target `name` that is not lowercase letters, digits and dashes; a backend `name` longer than 56 characters (its container, `driver-<name>`, may have at most 63); an empty `join.token` or `join.audience`; a target `kind` other than `kube` or `node`; a target `source` other than `existing`; and a `proxyServer` whose host is not a DNS name. The host must be a name, not an IP address, because the network policy allows the proxy by name (`toFQDNs`). Two rules the schema cannot express are checked only by the prober at startup, which then exits and restarts; as the Deployment is replaced rather than rolled, check them before an upgrade:

- `timeout` must be shorter than `interval`.
- Backend names must be distinct, and so must the target names within a backend.

### `instance`

The prober's config has an optional top-level `instance` (lowercase letters, digits and dashes) that names this prober installation; the chart requires it and sets it from the value of the same name. It is hashed into the name of the object the `kube-api` check writes on a target (`probe-<10 hex>`), so it is not visible in the name, but it keeps one installation's objects apart from another's on the same target. Without it, two probers that use the same backend and target names on one target overwrite each other's ConfigMap. Name it after the host cluster, for example `gazelle-cicdprod`.

### Versions

Both images carry the chart's version as their tag. `access_prober_backend_info` reports the driver's version in its `driver_version` label: on release tags it is the same version; on branch builds it is a Go pseudo-version (such as `v0.1.0-rc.1.0.20261210011847-49a92f9a8ed7`) and differs from the image tag.

## What the Teleport side must hold

Teleport's resources live in `giantswarm/teleport-fleet`, for the test cluster under `kubernetes/envs/test/templates/`, one file per resource:

- A **label on every target**: each Kubernetes cluster the prober checks must carry the Teleport label `access-prober-target: 'true'` (a label of the cluster as Teleport registers it, set where its Teleport agent is configured), because the role below matches on it. A target without it is not reachable for the bot, and its probe fails.
- A **role** that gives the bot what the checks need on the targets: the clusters with that label, as the Kubernetes group `access-prober`, which the target binds to a Role in the check's namespace (see [What a target needs for `kube-api`](../README.md#what-a-target-needs-for-kube-api)), and `list` and `read` on `kube_cluster`. The group has rights only where a RoleBinding names it.

  ```yaml
  apiVersion: resources.teleport.dev/v1
  kind: TeleportRoleV7
  metadata:
    name: access-prober
  spec:
    allow:
      kubernetes_labels:
        access-prober-target: 'true'
      kubernetes_groups:
      - access-prober
      kubernetes_resources:
      - kind: '*'
        name: '*'
        namespace: '*'
        verbs:
        - '*'
      rules:
      - resources: ['kube_cluster']
        verbs: ['list', 'read']
  ```

- A **bot** with that role. The targets see it as the Kubernetes user `bot-access-prober`; put that in the target's `params.expectUser`.

  ```yaml
  apiVersion: resources.teleport.dev/v1
  kind: TeleportBotV1
  metadata:
    name: access-prober
    namespace: teleport
  spec:
    roles:
    - access-prober
  ```

- A **join token** per host cluster, named as in the backend's `join.token`, with `join_method: kubernetes`, `bot_name` the bot and `roles: [Bot]`. It allows the chart's ServiceAccount as `<namespace>:<serviceaccount>`: the ServiceAccount is `access-prober`, and the namespace is the one the chart is installed into. It names the host cluster's ServiceAccount issuer (see [A host on another provider](#a-host-on-another-provider)):

  ```yaml
  apiVersion: resources.teleport.dev/v2
  kind: TeleportProvisionToken
  metadata:
    name: bot-access-prober-gazelle-cicdprod
    namespace: teleport
  spec:
    bot_name: access-prober
    join_method: kubernetes
    kubernetes:
      allow:
      - service_account: access-prober:access-prober
      type: oidc
      oidc:
        issuer: https://irsa.cicdprod.awsprod.gigantic.io
        insecure_allow_http_issuer: false
    roles:
    - Bot
  ```

The token file is the only place that names the host's issuer; the chart knows only a join method, a token name and an audience. The token's name is not a secret: Teleport checks the pod's ServiceAccount token against the issuer, its audience (the Teleport cluster's name) and the allowed ServiceAccount.

## Installing on a host cluster

Install the chart with Flux (a `HelmRelease` with an `OCIRepository` for the chart and the values in a ConfigMap), into its own namespace, for example `access-prober`, which must match the namespace in the token's `service_account`. After the install:

- The pod `access-prober-…` runs with two containers (`prober` and `driver-<backend>`) and becomes ready; its readiness is the prober's `/healthz` and does not depend on Teleport.
- Within about a minute `access_prober_driver_up{backend="…"}` is 1, `access_prober_backend_state` reads `healthy` and the probes `pass`. The README's [What to expect](../README.md#what-to-expect) has the details.

To look at the results on the host:

```
kubectl get --raw "/api/v1/namespaces/access-prober/pods/<pod>:8080/proxy/metrics" | grep -E '^access_prober_(check_status|driver_up|backend_state)' | grep -v ' 0$'
```

## Adding a second host cluster

One more join token in teleport-fleet, named for the new host and naming its issuer, and one more install on the host (in workload-clusters-fleet, the same files with the host's `instance` and the new `join.token`). The role, the bot and the targets stay as they are: the bot joins from several hosts with one token each.

## A host on another provider

The pod side is the same on every provider: the driver joins with a ServiceAccount token of the pod whose audience is the Teleport cluster's name, and the chart values do not change. What differs is the host's join token in teleport-fleet, which has to tell Teleport how to verify that token.

Read the host's issuer:

```
kubectl get --raw /.well-known/openid-configuration
```

- If that issuer URL answers from the internet, as on CAPA clusters with IRSA, the token takes `type: oidc` with that issuer, as above. Nothing has to change when the cluster's ServiceAccount signing key changes.
- If not, typically on-premises, the token takes `type: static_jwks` with the cluster's public keys, the output of

  ```
  kubectl get --raw /openid/v1/jwks
  ```

  as `jwks` under `static_jwks`. Replace it whenever the cluster's ServiceAccount signing key changes, or the join fails.

A host that should join with a cloud identity (`iam`, `azure`, `gcp`) instead of its ServiceAccount token needs a new join method: one entry in the driver's accepted join methods, one in the chart schema's `join.method` enum, and one branch in each of the chart's three join templates (`access-prober.teleport.joinVolume`, `joinVolumeMount` and `joinEnv` in `templates/_helpers.tpl`).

## Metrics in Grafana Cloud

The prober serves its metrics on port 8080 (`/metrics`). On a Giant Swarm cluster the `PodMonitor` has the label `observability.giantswarm.io/tenant: giantswarm`, so the cluster's Alloy scrapes it into the installation's Mimir, tenant `giantswarm`, with the platform labels (`cluster_id`, `installation`, …). Without that label (or `application.giantswarm.io/team`), Alloy silently does not scrape it.

Raw series do not leave the installation. Recording rules in `giantswarm/prometheus-rules` (`access-prober.grafana-cloud.rules.yml`, labelled `giantswarm.io/remote-write-target: grafana-cloud`) record six `aggregation:access_prober_*` series, and the `mimir-to-grafana-cloud` Prometheus of each management cluster reads the `giantswarm` tenant and remote-writes those to Grafana Cloud. That is why the default tenant is `giantswarm`: with another tenant the series stay on the installation. The rules produce nothing where no prober runs.

## Moving to another host cluster

Install on the new host (with its own token and its own `instance`), run both until the new one passes, then uninstall the old one and remove its token. Running both at once is safe because of `instance`: each installation writes its own objects on the targets.

## When the join fails

The pod stays up when the driver cannot join: the driver restarts `tbot` with a growing delay, `access_prober_driver_up` stays 1, the probes `fail` with `no kubeconfig yet`, and `access_prober_backend_state` reads `rejected` (or `unreachable` when the proxy cannot be reached). No container restarts. The reason is in the driver's log (`kubectl logs <pod> -c driver-<backend>`), in a `tbot exited; starting it again` line that carries `tbot`'s error, and in the prober's `backend state changed` line.

- A join token that does not exist on the Teleport cluster read like this in the chart's test on kind (`tbot`'s error, shortened):

  ```
  tbot exited; starting it again  exit="exit code 1: ERROR: ... joining with token: receiving ServerInit message: reading response from gRPC stream: token expired or not found"
  ```

  A wrong audience, a wrong or unreachable issuer, an outdated `static_jwks` or a ServiceAccount that the token does not allow fail at the same step, the join, with `tbot`'s reason in the same line; their exact wording has not been recorded yet. Check, in this order: the token exists (`tctl get token/<name>`); its `service_account` is `<namespace>:access-prober` for the namespace the chart runs in; the backend's `join.audience` is the Teleport cluster's name; the token's issuer is the one `kubectl get --raw /.well-known/openid-configuration` shows on the host (or its `static_jwks` matches `kubectl get --raw /openid/v1/jwks`). Teleport's audit log has the failed join with Teleport's own reason.
- A proxy that cannot be resolved or reached shows as `unreachable` and a connection error in the same log line; check `proxyServer` and, with `ciliumNetworkPolicy.enabled`, that DNS works from the pod.
