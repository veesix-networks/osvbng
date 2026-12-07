{{/*
Copyright 2026 The osvbng Authors
Licensed under the GNU Affero General Public License v3.0 or later.
SPDX-License-Identifier: AGPL-3.0-or-later
*/}}

{{- define "osvbng-up.labels" -}}
app.kubernetes.io/name: osvbng-up
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version }}
osvbng.veesix.net/user-plane: {{ .Values.logicalUp }}
{{- end -}}

{{- define "osvbng-up.selector" -}}
app.kubernetes.io/name: osvbng-up
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "osvbng-up.image" -}}
{{- $tag := .Values.image.tag | default .Chart.AppVersion -}}
{{- if .Values.image.registry -}}
{{ printf "%s/%s:%s" .Values.image.registry .Values.image.repository $tag }}
{{- else -}}
{{ printf "%s:%s" .Values.image.repository $tag }}
{{- end -}}
{{- end -}}

{{/* The networks annotation (multus-cni.md): one entry per port with
a device, the pod-side interface named by the role. A DPDK port on
vfio-pci needs no CNI (ADR 0052 point 2); an mlx5 port carries a
device beside its resource, because the PMD does not probe a port
whose kernel netdev is outside the pod (ADR 0052 amendment of
2026-11-30, point 3). */}}
{{- define "osvbng-up.networks" -}}
{{- $nets := list -}}
{{- range .Values.ports -}}
{{- if .device -}}
{{- $nets = append $nets (dict "name" (printf "%s-%s" $.Release.Name .role) "interface" .role) -}}
{{- end -}}
{{- end -}}
{{- toJson $nets -}}
{{- end -}}

{{/* The driver's host-ports: each af_packet role maps to itself,
because the annotation already named the pod-side device by its
role. A port with a resource is a DPDK port whatever else it
carries, never an af_packet one. */}}
{{- define "osvbng-up.hostPorts" -}}
{{- $pairs := list -}}
{{- range .Values.ports -}}
{{- if and .device (not .resource) -}}
{{- $pairs = append $pairs (printf "%s:%s" .role .role) -}}
{{- end -}}
{{- end -}}
{{- join ";" $pairs -}}
{{- end -}}

{{/* The driver's dpdk-ports: role to device plugin resource, whose
address the kubelet puts in PCIDEVICE_<RESOURCE> (ADR 0052 point 2). */}}
{{- define "osvbng-up.dpdkPorts" -}}
{{- $pairs := list -}}
{{- range .Values.ports -}}
{{- if .resource -}}
{{- $pairs = append $pairs (printf "%s:%s" .role .resource) -}}
{{- end -}}
{{- end -}}
{{- join ";" $pairs -}}
{{- end -}}

{{/* The container's capabilities: the four of ADR 0050 point 10, and
NET_RAW when a port is mlx5 (a resource and a device): without it the
PMD's probe fails at its first transmit object (MLX-6). */}}
{{- define "osvbng-up.capabilities" -}}
{{- $caps := list "NET_ADMIN" "SYS_ADMIN" "IPC_LOCK" "SYS_NICE" -}}
{{- range .Values.ports -}}
{{- if and .device .resource -}}
{{- $caps = append $caps "NET_RAW" | uniq -}}
{{- end -}}
{{- end -}}
{{- toJson $caps -}}
{{- end -}}

{{/* The extended resources a container requests, as request and limit
alike: tun and vhost-net (ADR 0051) and one device per DPDK port. */}}
{{- define "osvbng-up.devices" -}}
{{ .Values.devices.tun }}: "1"
{{ .Values.devices.vhostNet }}: "1"
{{- range .Values.ports }}
{{- if .resource }}
{{ .resource }}: "1"
{{- end }}
{{- end }}
{{- end -}}
