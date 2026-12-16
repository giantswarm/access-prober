{{/* vim: set filetype=mustache: */}}
{{/*
Expand the name of the chart.
*/}}
{{- define "name" -}}
{{- .Chart.Name | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/*
Create chart name and version as used by the chart label. A label value is at
most 63 characters and begins and ends alphanumeric: the cut of a long version
(a branch build's <version>-dev.<branch>.<date>.<time>.<sha>, or the
<version>+<digest> helm-controller installs) can land on any run of ".", "_"
(from "+") and "-", so the whole run is trimmed.
*/}}
{{- define "chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimAll "-._" -}}
{{- end -}}

{{/*
Common labels
*/}}
{{- define "labels.common" -}}
app: {{ include "name" . | quote }}
{{ include "labels.selector" . }}
app.kubernetes.io/managed-by: {{ .Release.Service | quote }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
application.giantswarm.io/team: {{ index .Chart.Annotations "io.giantswarm.application.team" | quote }}
helm.sh/chart: {{ include "chart" . | quote }}
{{- end -}}

{{/*
Selector labels
*/}}
{{- define "labels.selector" -}}
app.kubernetes.io/name: {{ include "name" . | quote }}
app.kubernetes.io/instance: {{ .Release.Name | quote }}
{{- end -}}

{{/*
The image of a container: <registry.domain>/<name>:<tag>, the tag defaulting
to the chart's appVersion. Takes a dict with "root" (the chart's context) and
"image" (a map with name and tag).
*/}}
{{- define "access-prober.image" -}}
{{- printf "%s/%s:%s" .root.Values.registry.domain .image.name (.image.tag | default .root.Chart.AppVersion) -}}
{{- end -}}

{{/*
A loopback address of the driver of backend number "index" (from 0): its gRPC
listener is 9090+10*index, and "offset" 1 and 2 are its HTTP proxy and tbot's
diagnostics listener.
*/}}
{{- define "access-prober.driverAddress" -}}
{{- printf "127.0.0.1:%d" (add 9090 (mul 10 .index) .offset) -}}
{{- end -}}

{{/*
The security context of every container: PSS restricted with a read-only root
file system.
*/}}
{{- define "access-prober.containerSecurityContext" -}}
allowPrivilegeEscalation: false
capabilities:
  drop:
  - ALL
readOnlyRootFilesystem: true
runAsNonRoot: true
runAsUser: 65532
runAsGroup: 65532
seccompProfile:
  type: RuntimeDefault
{{- end -}}

{{/*
Fails the render, naming the value, when a required value is missing or a
backend has a kind the chart has no driver for. The values schema checks the
shape of the values; this checks what it cannot.
*/}}
{{- define "access-prober.validate" -}}
{{- $_ := required "instance is required: name this installation, normally after the host cluster" .Values.instance -}}
{{- if not .Values.backends -}}
{{- fail "backends is required: configure at least one backend" -}}
{{- end -}}
{{- range $i, $b := .Values.backends -}}
{{- if ne $b.kind "teleport" -}}
{{- fail (printf "backends[%d].kind %q is not supported: the only kind is teleport" $i $b.kind) -}}
{{- end -}}
{{- $_ := required (printf "backends[%d].teleport is required with kind teleport" $i) $b.teleport -}}
{{- if not (include "access-prober.teleport.targets" $b) -}}
{{- fail (printf "backends[%d].targets needs at least one target of kind kube" $i) -}}
{{- end -}}
{{- range $b.targets -}}
{{- if eq (.source | default "existing") "managed" -}}
{{- if not $.Values.managedTargets.kube.enabled -}}
{{- fail (printf "backends[%d] target %s has source managed, but managedTargets.kube.enabled is false" $i .name) -}}
{{- end -}}
{{- if not (and .clientKind .clientVersion) -}}
{{- fail (printf "backends[%d] target %s: source managed needs clientKind and clientVersion" $i .name) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- with .Values.managedTargets.kube -}}
{{- if .enabled -}}
{{- if not .impersonate.users -}}
{{- fail "managedTargets.kube.impersonate.users is required when managedTargets.kube.enabled is true" -}}
{{- end -}}
{{- if not .impersonate.groups -}}
{{- fail "managedTargets.kube.impersonate.groups is required when managedTargets.kube.enabled is true" -}}
{{- end -}}
{{- range .impersonate.users -}}
{{- if hasPrefix "system:" . -}}
{{- fail (printf "managedTargets.kube.impersonate.users must not list a system: user, found %s" .) -}}
{{- end -}}
{{- end -}}
{{- range .impersonate.groups -}}
{{- if and (hasPrefix "system:" .) (ne . "system:authenticated") -}}
{{- fail (printf "managedTargets.kube.impersonate.groups must not list a system: group other than system:authenticated, found %s" .) -}}
{{- end -}}
{{- end -}}
{{- if not (without .impersonate.groups "system:authenticated") -}}
{{- fail "managedTargets.kube.impersonate.groups needs at least one group besides system:authenticated" -}}
{{- end -}}
{{- if or (eq .namespace .probeNamespace) (eq .namespace $.Release.Namespace) (eq .probeNamespace $.Release.Namespace) -}}
{{- fail "managedTargets.kube.namespace, probeNamespace and the release namespace must differ" -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/*
The Kubernetes groups the targets of managed kube targets may impersonate: the
configured ones and system:authenticated, which Teleport always adds, once each.
*/}}
{{- define "access-prober.managedTargets.groups" -}}
{{- append .Values.managedTargets.kube.impersonate.groups "system:authenticated" | uniq | toYaml -}}
{{- end -}}

{{/*
The distinct refs of a backend's kube targets, one per line; a target's ref
defaults to its name, as in the prober.
*/}}
{{- define "access-prober.teleport.targets" -}}
{{- $refs := list -}}
{{- range .targets -}}
{{- if eq .kind "kube" -}}
{{- $refs = append $refs (.ref | default .name) -}}
{{- end -}}
{{- end -}}
{{- $refs | uniq | join "\n" -}}
{{- end -}}

{{/*
What the driver of a backend needs to join Teleport with its join method:
a volume, its mount and environment. Each takes a dict with "index" (the
backend's number) and "join" (its teleport.join). The kubernetes method
joins with a projected ServiceAccount token whose audience is the Teleport
cluster's name; tbot reads it from KUBERNETES_TOKEN_PATH.
*/}}
{{- define "access-prober.teleport.joinVolume" -}}
{{- if eq .join.method "kubernetes" -}}
- name: join-{{ .index }}
  projected:
    sources:
    - serviceAccountToken:
        path: join-sa-token
        expirationSeconds: 600
        audience: {{ .join.audience | quote }}
{{- else -}}
{{- fail (printf "backends[%d].teleport.join.method %q is not supported" .index .join.method) -}}
{{- end -}}
{{- end -}}

{{- define "access-prober.teleport.joinVolumeMount" -}}
{{- if eq .join.method "kubernetes" -}}
- name: join-{{ .index }}
  mountPath: /var/run/secrets/tokens
  readOnly: true
{{- else -}}
{{- fail (printf "backends[%d].teleport.join.method %q is not supported" .index .join.method) -}}
{{- end -}}
{{- end -}}

{{- define "access-prober.teleport.joinEnv" -}}
{{- if eq .join.method "kubernetes" -}}
- name: KUBERNETES_TOKEN_PATH
  value: /var/run/secrets/tokens/join-sa-token
{{- else -}}
{{- fail (printf "backends[%d].teleport.join.method %q is not supported" .index .join.method) -}}
{{- end -}}
{{- end -}}
