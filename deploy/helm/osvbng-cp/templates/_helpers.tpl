{{/*
Copyright 2026 The osvbng Authors
Licensed under the GNU Affero General Public License v3.0 or later.
SPDX-License-Identifier: AGPL-3.0-or-later
*/}}

{{/* The release name names every object: the configuration Secrets
are <release>-gen-<n> (ADR 0050 point 2), so a second CP release in
the namespace never reads the first one's generations. */}}
{{- define "osvbng-cp.labels" -}}
app.kubernetes.io/name: osvbng-cp
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version }}
{{- end -}}

{{- define "osvbng-cp.selector" -}}
app.kubernetes.io/name: osvbng-cp
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "osvbng-cp.image" -}}
{{- $tag := .image.tag | default .chart.AppVersion -}}
{{- if .image.registry -}}
{{ printf "%s/%s:%s" .image.registry .image.repository $tag }}
{{- else -}}
{{ printf "%s:%s" .image.repository $tag }}
{{- end -}}
{{- end -}}

{{- define "osvbng-cp.gnmiTLS" -}}
{{- if and .Values.gnmi.tlsSecretName .Values.gnmi.usersSecretName -}}true{{- end -}}
{{- end -}}

{{/* NETCONF is served with a host key (ADR 0061 point 9). */}}
{{- define "osvbng-cp.netconf" -}}
{{- if .Values.netconf.hostKeySecretName -}}true{{- end -}}
{{- end -}}

{{/* The Restricted Pod Security Standard (ADR 0050 point 10): the CP
and Redis need no privilege at all. */}}
{{- define "osvbng-cp.restricted" -}}
allowPrivilegeEscalation: false
runAsNonRoot: true
capabilities:
  drop: ["ALL"]
seccompProfile:
  type: RuntimeDefault
{{- end -}}
