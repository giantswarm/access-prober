# Deploying access-prober

The Helm chart in `helm/access-prober` runs one pod on a host cluster: the prober, and for each backend a Teleport driver sidecar (`driver-<backend name>`, image `giantswarm/access-prober-driver-teleport`, which contains `tbot`). The prober talks to each driver over loopback. The driver joins a Teleport cluster as a bot with the `kubernetes` join method, using a ServiceAccount token of the pod, so the chart holds no secret and the pod needs no credential.

Everything that names the host cluster or the Teleport cluster is a value. The chart is released to `oci://gsoci.azurecr.io/charts/giantswarm/access-prober`, and both images carry the chart's version as their tag.

## Values

A complete values file for one host cluster and one Teleport cluster:

```yaml
instance: cluster-a
ciliumNetworkPolicy:
  enabled: true          # where the host cluster runs Cilium
backends:
- name: teleport-test    # the backend's name: a metric label, and the sidecar is driver-teleport-test
  kind: teleport         # the only kind
  teleport:
    proxyServer: teleport.example.com:443   # a DNS name, not an IP address
    join:
      method: kubernetes                     # the only method
      token: bot-access-prober-cluster-a  # the name of the join token, not a secret
      audience: teleport.example.com  # the Teleport cluster's name
    credentialTTL: 20m                       # default 20m
    renewalInterval: 5m                      # default 5m, shorter than credentialTTL
  targets:
  - name: eks
    ref: teleport.example.com         # the Kubernetes cluster's name in Teleport
    kind: kube
    params:
      namespace: access-prober
      expectUser: bot-access-prober
```

- `instance` (required) names this installation; see [`instance`](#instance) below.
- `backends` (required, at least one): each backend gets its own driver sidecar, its own ServiceAccount token volume with its own `audience`, and its own loopback ports (backend number `i`, from 0, uses 9090+10i to 9092+10i). Unknown keys in a backend are rejected by the values schema.
- `targets` are copied unchanged into the prober's config; the README's [Targets and their `ref`](../README.md#targets-and-their-ref) and [What a target needs for `kube-api`](../README.md#what-a-target-needs-for-kube-api) say what they mean. A target's `ref` defaults to its `name`. The driver of a backend is started with one `--target` per distinct `ref` of its `kube` targets, so every backend needs at least one `kube` target.
- `interval` (30s) and `timeout` (20s) are the prober's.
- `monitoring.enabled` (true) renders a `PodMonitor` where the cluster has the `monitoring.coreos.com/v1` API; `monitoring.tenant` (`giantswarm`) is its `observability.giantswarm.io/tenant` label, see [Metrics](#metrics).
- `ciliumNetworkPolicy.enabled` renders a `CiliumNetworkPolicy` where the cluster has the `cilium.io/v2` API: egress only to DNS and to each backend's proxy (by name, with `toFQDNs`, on the proxy's port), ingress only to the metrics port 8080 from inside the cluster. The prober needs no access to the host cluster's API, and the pod mounts no API token.
- `image`, `drivers.teleport.image` and `registry.domain` default to the images of the chart's own version; `resources` and `drivers.teleport.resources` set the requests and limits. The chart's README (`helm/access-prober/README.md`) lists every value.

The render fails, naming the value, when `instance` or `backends` is empty, when a backend's `kind` is not `teleport`, or when a backend has no `kube` target.

The values schema rejects, before anything is installed, the values the prober or the driver would refuse at startup: an `instance`, backend `name` or target `name` that is not lowercase letters, digits and dashes; a backend `name` longer than 56 characters (its container, `driver-<name>`, may have at most 63); an empty `join.token` or `join.audience`; a target `kind` other than `kube` or `node`; a target `source` other than `existing` or `managed`; and a `proxyServer` whose host is not a DNS name. The host must be a name, not an IP address, because the network policy allows the proxy by name (`toFQDNs`). Two rules the schema cannot express are checked only by the prober at startup, which then exits and restarts; as the Deployment is replaced rather than rolled, check them before an upgrade:

- `timeout` must be shorter than `interval`.
- Backend names must be distinct, and so must the target names within a backend.

### `instance`

The prober's config has an optional top-level `instance` (lowercase letters, digits and dashes) that names this prober installation; the chart requires it and sets it from the value of the same name. It is hashed into the name of the object the `kube-api` check writes on a target (`probe-<10 hex>`), so it is not visible in the name, but it keeps one installation's objects apart from another's on the same target. Without it, two probers that use the same backend and target names on one target overwrite each other's ConfigMap. Name it after the host cluster, for example `cluster-a`.

### Versions

Both images carry the chart's version as their tag. `access_prober_backend_info` reports the driver's version in its `driver_version` label: on release tags it is the same version; on branch builds it is a Go pseudo-version (such as `v0.1.0-rc.1.0.20261210011847-49a92f9a8ed7`) and differs from the image tag.

## What the Teleport side must hold

The Teleport cluster needs the resources below. They are shown as resources of the Teleport Kubernetes operator; create them with `tctl` instead if that is how you manage Teleport.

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
    name: bot-access-prober-cluster-a
    namespace: teleport
  spec:
    bot_name: access-prober
    join_method: kubernetes
    kubernetes:
      allow:
      - service_account: access-prober:access-prober
      type: oidc
      oidc:
        issuer: https://oidc.example.com
        insecure_allow_http_issuer: false
    roles:
    - Bot
  ```

The token file is the only place that names the host's issuer; the chart knows only a join method, a token name and an audience. The token's name is not a secret: Teleport checks the pod's ServiceAccount token against the issuer, its audience (the Teleport cluster's name) and the allowed ServiceAccount.

## Managed kube targets

A managed target is a Kubernetes cluster registered in Teleport only to be probed, so that the prober can judge how Teleport behaves with one client version. It is a Teleport kube agent: a separate Helm release of the real `teleport-kube-agent` chart (`oci://gsoci.azurecr.io/charts/giantswarm/teleport-kube-agent`), installed beside this chart on the host cluster, for example by Flux. This chart renders no agent. With `managedTargets.kube.enabled: true` it renders only what the agents stand on: two namespaces, the one ServiceAccount every target runs as, and narrowed rights. Each release pins one chart version, which fixes the agent version; the target's prober entry carries that agent version as its `clientVersion`.

A target runs the chart's defaults. Only the values below differ from a real cluster's agent:

| Value | Real cluster | Managed target | Why |
|---|---|---|---|
| `rbac.create` | `true` | `false` | The narrowed rights below replace the chart's wide ClusterRole. |
| `serviceAccount.create`, `serviceAccount.name` | `true`, the release's name | `false`, `access-prober-target` | Every target runs as the one ServiceAccount this chart creates, so the rights and the join token name one subject and do not change with the list of versions. |
| Replicas | 3, with a disruption budget | 1, disruption budget off | A budget of one on one replica would block node drains on the host. |
| Join | `token` method, token value in a Secret | `kubernetes` method, the token's name only, a projected ServiceAccount token | No secret value is stored anywhere. |
| `joinTokenSecret.name` | default | `<release name>-join-token` | Several releases share one namespace. |
| Namespace | `kube-system` | `managedTargets.kube.namespace` | Keeps the chart's Secret rights away from everything else. |
| Cluster name, proxy address | the cluster's own | a name per target and instance, and the test Teleport's address | |
| Labels | the cluster's own | the labels below | The Teleport role selects the targets by them. |

The release is named `access-prober-target-<chart version with dashes>`, its cluster is registered in Teleport as `access-prober-<instance>-tka-<chart version with dashes>`, and the prober target is called `tka-<chart version with dashes>`:

```yaml
- name: tka-0-13-0
  ref: access-prober-cluster-a-tka-0-13-0   # the cluster's name in Teleport
  kind: kube
  source: managed                          # needs clientKind and clientVersion
  clientKind: teleport-kube-agent
  clientVersion: 18.11.12                  # the agent's version, not the chart's
  params:
    namespace: access-prober-probe         # managedTargets.kube.probeNamespace
    expectUser: bot-access-prober
```

### The values of a target release

The same block is written twice in every target's values file: once at the root and once under `teleport-kube-agent:`. The chart's values schema accepts and ignores a key in the wrong place, and the layout changed between chart versions (0.10.8 reads the root, 0.11.1 and newer read `teleport-kube-agent:`). A block in only one layout would install the defaults on the other, the wide ClusterRole included (a `serviceAccount` block in only one layout fails loudly instead: the release creates ServiceAccounts of its own, which the join token does not allow, so it never becomes Ready. Such a release must be removed without its hooks, `helm uninstall --no-hooks` or `spec.uninstall.disableHooks: true`, because its own hook ServiceAccount has no rights and the post-delete hook would hang). Shown for chart 0.13.0 on `cluster-a`, once:

```yaml
roles: kube
proxyAddr: teleport.example.com:443
kubeClusterName: access-prober-cluster-a-tka-0-13-0
teleportClusterName: teleport.example.com
joinParams:
  method: kubernetes
  tokenName: access-prober-target-cluster-a   # the join token below
joinTokenSecret:
  name: access-prober-target-0-13-0-join-token
labels:
  access-prober-target: "true"
  access-prober-source: managed
  access-prober-instance: cluster-a
  access-prober-chart-version: 0.13.0
  access-prober-client-version: 18.11.12
rbac:
  create: false
serviceAccount:
  create: false
  name: access-prober-target                   # created by this chart
highAvailability:
  replicaCount: 1
  podDisruptionBudget:
    enabled: false
```

Chart 0.10.8 has no `teleportClusterName`; its root block also sets `extraEnv`, `extraVolumes` and `extraVolumeMounts` to mount a projected ServiceAccount token with the Teleport cluster's name as audience and to point `KUBERNETES_TOKEN_PATH` at it.

Render every release with its values before it is deployed, and check the output; the check holds for every version:

```bash
helm template access-prober-target-0-13-0 oci://gsoci.azurecr.io/charts/giantswarm/teleport-kube-agent \
  --version 0.13.0 --namespace access-prober-targets --api-versions monitoring.coreos.com/v1 -f values.yaml
```

- no object of kind `ClusterRole` or `ClusterRoleBinding`;
- no object of kind `ServiceAccount`, and `access-prober-target` as the `serviceAccountName` of the StatefulSet's pod and of the post-delete hook's Job;
- one StatefulSet with `replicas: 1`, a `readinessProbe` on `/readyz` and a `livenessProbe` on `/healthz`;
- no `PodDisruptionBudget`;
- the image tag is the agent version;
- the pod has the environment variable `KUBERNETES_TOKEN_PATH` and a projected ServiceAccount token with the Teleport cluster's name as audience, exactly once each;
- the config's `kube_cluster_name`, `proxy_server`, join method and the five labels are as above;
- one Secret named `<release name>-join-token` whose only content is the token's name.

### What this chart creates on the host

With `managedTargets.kube.enabled: true` the chart renders two Namespaces, `managedTargets.kube.namespace` (default `access-prober-targets`, for the target releases and nothing else) and `managedTargets.kube.probeNamespace` (default `access-prober-probe`, holding nothing but the probe's ConfigMaps), the ServiceAccount `access-prober-target` in the targets namespace, and these rights. The two namespaces and the release namespace must differ, and `impersonate.users` and `impersonate.groups` are required; the render fails otherwise. `system:authenticated` is always added to the groups, because Teleport adds it to every request. The render refuses an empty name, a user that starts with `system:`, a group that starts with `system:` other than `system:authenticated` (a group such as `system:masters` would let the targets act as cluster-admin), and a list of groups with nothing in it besides `system:authenticated`; the schema refuses empty names before that.

| Subject | Right | Scope |
|---|---|---|
| The ServiceAccount `access-prober-target` of the targets namespace, which every target runs as | `impersonate` on users | Only the users of `impersonate.users`, by name. |
| The same | `impersonate` on groups | Only the groups of `impersonate.groups` and `system:authenticated`, by name. |
| The same | Secrets: `get`, `list`, `delete` | Only in the targets namespace. This is what the chart's post-delete hook needs, as `rbac.create: false` leaves out its Role. |
| The same, through a Role and binding that each target release brings (from the real chart, not this one) | Secrets: `create`, `get`, `update`, `patch` | Only in the targets namespace: the agents' state. |
| The group of `impersonate.groups` (`access-prober`) | ConfigMaps: `create`, `get`, `update`, `delete` | Only in the probe namespace. |

There is no impersonation of ServiceAccounts, no `get` on pods and no rule without `resourceNames` cluster-wide. The subject is that one ServiceAccount, so adding a version changes no rights, and no binding gives another ServiceAccount of the targets namespace any of them. The boundary is still the right to create pods in the targets namespace: whoever has it can run a pod as `access-prober-target`. Each target can read the others' state Secrets, because every release's Role covers all Secrets of the namespace. The ClusterRole is `access-prober-target`, the Role of the delete hook `access-prober-target-hooks` and the Role of the probe `access-prober-probe` (names follow the chart's name). The prober itself gets none of this and still mounts no API token.

### What the Teleport side must hold for managed targets

- The label `access-prober-target: 'true'` on every target, and the role and bot above. The role of the previous section already selects the targets by it. The other labels (`access-prober-source: managed`, instance, chart version, agent version) let a role or the dashboard tell managed targets apart.
- A **join token** with the system role `Kube` (not `Bot`), method `kubernetes`, and one `allow` line: `service_account: access-prober-targets:access-prober-target`. It does not change when a version is added or removed.

A join token with the role `Kube` is not bound to a Kubernetes cluster name, so whoever can use it can register a cluster under any name. That is a reason to keep such a token to a test Teleport cluster.

### Adding and removing a version

Only the host cluster's configuration changes. The Teleport side stays as it is, because every target joins as the same ServiceAccount.

- Host cluster configuration, to add a version: the three files of its release (a chart source pinned to the version, the release, and its values file as above), and one target entry in the values of this chart's release. The chart source carries no Renovate `# repo:` comment, so the pin is never bumped; to move to a newer chart, add a version. The target releases depend on this chart's release, which owns their namespace and rights.
- **Keep Helm's release records out of the targets namespace.** Each target's release must store them in the prober's namespace (for Flux, `spec.storageNamespace` of its `HelmRelease` is the prober's namespace). The agents' Secret rights cover every Secret of the targets namespace, and the delete hook's Role can delete them, so records stored there could be rewritten or removed by an agent.
- To remove a version, delete the same three files and the target entry. The chart's post-delete hook removes the agent's state Secret, which is what the Role `access-prober-target-hooks` is for.
- The list: one entry per chart version that a supported Giant Swarm release ships, and at most six. Pod security is the host cluster's own policy, and this chart sets none; a chart version whose pods the host's policy rejects is not added, and no exception is made for it. A version outside that rule is not added without asking the maintainers of this repository.

### What to expect

- **v18 agents read unhealthy in Teleport.** Teleport's Kubernetes health check asks for blanket impersonation rights, which the narrowed rights deny, so a v18 agent is shown as unhealthy ("missing required Kubernetes permissions"). This is accepted, not avoided. It does not affect serving, nor the pod's readiness. v17 agents have no such health check. Agents of every version, v17 included, log one warning at startup that they cannot impersonate at the cluster level, which is expected with the narrowed rights. A stored `health_check_config` named `default-kube` with a label expression can leave such clusters out of the check; this chart does not manage it.
- **A target that does not come up fails its own release,** and only that one: the chart's readiness probe keeps a pod that has not connected from becoming Ready. The prober and the other targets are separate releases and are not affected.
- **A restarting target reads `fail`** on the dashboard until it is back, not `skipped`.
- **Switching managed targets off deletes the targets namespace and everything in it,** the target releases' objects included. Remove the target releases first: a target release that is uninstalled after its rights are gone (the targets switched off, or this chart's release removed first) hangs in its post-delete hook, because the targets namespace, the ServiceAccount the hook runs as and its right to list Secrets are then gone. To end it, switch managed targets back on (or reinstall this chart's release) so the hook has its namespace and rights again and the uninstall finishes; if that is not possible, uninstall the target release without its hooks (`helm uninstall --no-hooks`, or `spec.uninstall.disableHooks: true` on a Flux `HelmRelease`). If the targets namespace still exists, also delete the agent's state Secret, `<release name>-0-state`, by hand; with the namespace gone, the Secret is gone too.

## Installing on a host cluster

Install the chart with Flux (a `HelmRelease` with an `OCIRepository` for the chart and the values in a ConfigMap), into its own namespace, for example `access-prober`, which must match the namespace in the token's `service_account`. After the install:

- The pod `access-prober-…` runs with two containers (`prober` and `driver-<backend>`) and becomes ready; its readiness is the prober's `/healthz` and does not depend on Teleport.
- Within about a minute `access_prober_driver_up{backend="…"}` is 1, `access_prober_backend_state` reads `healthy` and the probes `pass`. The README's [What to expect](../README.md#what-to-expect) has the details.

To look at the results on the host:

```
kubectl get --raw "/api/v1/namespaces/access-prober/pods/<pod>:8080/proxy/metrics" | grep -E '^access_prober_(check_status|driver_up|backend_state)' | grep -v ' 0$'
```

## Adding a second host cluster

One more join token on the Teleport cluster, named for the new host and naming its issuer, and one more install on the host, with the same values except the host's `instance` and the new `join.token`. The role, the bot and the targets stay as they are: the bot joins from several hosts with one token each.

## A host on another provider

The pod side is the same on every provider: the driver joins with a ServiceAccount token of the pod whose audience is the Teleport cluster's name, and the chart values do not change. What differs is the host's join token on the Teleport cluster, which has to tell Teleport how to verify that token.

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

## Metrics

The prober serves its metrics on port 8080 (`/metrics`); the README's [Reading results](../README.md#reading-results) says what they mean. With `monitoring.enabled`, the chart renders a `PodMonitor` for that port where the cluster has the `monitoring.coreos.com/v1` API, for any Prometheus Operator–compatible scraper.

The `PodMonitor` carries the label `observability.giantswarm.io/tenant`, set from `monitoring.tenant`. On Giant Swarm clusters this label selects the tenant the series are stored in, and a `PodMonitor` without it is not scraped. Elsewhere it does nothing unless your scraper selects on it.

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
