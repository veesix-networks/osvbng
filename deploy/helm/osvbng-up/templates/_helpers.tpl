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

{{/* The links of every port, flattened: a port bound to one device is
one link named by its role, a port with members (ADR 0111 amendment of
2026-12-15) one link per member named <role>-<n> in the members' order.
Each link is role, name (its interface in the pod and the suffix of its
attachment), and the device and resource it was given. Everything
below reads this list, so a member is bound exactly as a port is. */}}
{{- define "osvbng-up.links" -}}
{{- $links := list -}}
{{- range .Values.ports -}}
{{- $port := . -}}
{{- if .members -}}
{{- if or .device .resource -}}{{ fail (printf "ports: role %s has members, so its devices are theirs" .role) }}{{- end -}}
{{- range $i, $m := .members -}}
{{- $name := printf "%s-%d" $port.role $i -}}
{{- if and $m.device (gt (len $name) 15) -}}{{ fail (printf "ports: role %s is too long for its members' interface names (%s is over 15 characters)" $port.role $name) }}{{- end -}}
{{- $links = append $links (dict "role" $port.role "name" $name "device" ($m.device | default "") "resource" ($m.resource | default "")) -}}
{{- end -}}
{{- else -}}
{{- $links = append $links (dict "role" .role "name" .role "device" (.device | default "") "resource" (.resource | default "")) -}}
{{- end -}}
{{- end -}}
{{- toJson $links -}}
{{- end -}}

{{/* The networks annotation (multus-cni.md): one entry per link with
a device, the pod-side interface named by the link. A DPDK port on
vfio-pci needs no CNI (ADR 0052 point 2); an mlx5 port carries a
device beside its resource, because the PMD does not probe a port
whose kernel netdev is outside the pod (ADR 0052 amendment of
2026-11-30, point 3). */}}
{{- define "osvbng-up.networks" -}}
{{- $nets := list -}}
{{- range (include "osvbng-up.links" . | fromJsonArray) -}}
{{- if .device -}}
{{- $nets = append $nets (dict "name" (printf "%s-%s" $.Release.Name .name) "interface" .name) -}}
{{- end -}}
{{- end -}}
{{- toJson $nets -}}
{{- end -}}

{{/* One binding of the driver's host-ports or dpdk-ports per role, its
links joined with "+" in order: the role's members (ADR 0111 point 1).
The key says which of a link's fields names it to the driver. */}}
{{- define "osvbng-up.bindings" -}}
{{- $by := dict -}}
{{- $order := list -}}
{{- range .links -}}
{{- if not (hasKey $by .role) -}}{{- $order = append $order .role -}}{{- end -}}
{{- $_ := set $by .role (append (get $by .role | default list) (get . $.key)) -}}
{{- end -}}
{{- $pairs := list -}}
{{- range $order -}}
{{- if $.hostOrder -}}
{{- $pairs = append $pairs (printf "%s:%s" (join "+" (get $by .)) .) -}}
{{- else -}}
{{- $pairs = append $pairs (printf "%s:%s" . (join "+" (get $by .))) -}}
{{- end -}}
{{- end -}}
{{- join ";" $pairs -}}
{{- end -}}

{{/* The driver's host-ports: each af_packet link's interface in the
pod, which the annotation named, to its role. A link with a resource
is a DPDK one whatever else it carries, never an af_packet one. */}}
{{- define "osvbng-up.hostPorts" -}}
{{- $links := list -}}
{{- range (include "osvbng-up.links" . | fromJsonArray) -}}
{{- if and .device (not .resource) -}}{{- $links = append $links . -}}{{- end -}}
{{- end -}}
{{- include "osvbng-up.bindings" (dict "links" $links "key" "name" "hostOrder" true) -}}
{{- end -}}

{{/* The driver's dpdk-ports: role to device plugin resource, whose
address the kubelet puts in PCIDEVICE_<RESOURCE> (ADR 0052 point 2). */}}
{{- define "osvbng-up.dpdkPorts" -}}
{{- $links := list -}}
{{- range (include "osvbng-up.links" . | fromJsonArray) -}}
{{- if .resource -}}{{- $links = append $links . -}}{{- end -}}
{{- end -}}
{{- include "osvbng-up.bindings" (dict "links" $links "key" "resource" "hostOrder" false) -}}
{{- end -}}

{{/* The container's capabilities: the four of ADR 0050 point 10, and
NET_RAW and SYS_RAWIO when a link is mlx5 (a resource and a device):
without the first the PMD's probe fails at its first transmit object
(MLX-6), and the card gives rule tables past its own only to a
process with the second, which is how it spreads what it reads no IP
in by both MAC addresses (ADR 0130 point 5). */}}
{{- define "osvbng-up.capabilities" -}}
{{- $caps := list "NET_ADMIN" "SYS_ADMIN" "IPC_LOCK" "SYS_NICE" -}}
{{- range (include "osvbng-up.links" . | fromJsonArray) -}}
{{- if and .device .resource -}}
{{- $caps = concat $caps (list "NET_RAW" "SYS_RAWIO") | uniq -}}
{{- end -}}
{{- end -}}
{{- toJson $caps -}}
{{- end -}}

{{/* The extended resources a container requests, as request and limit
alike: tun and vhost-net (ADR 0051) and one device per DPDK link. */}}
{{- define "osvbng-up.devices" -}}
{{ .Values.devices.tun }}: "1"
{{ .Values.devices.vhostNet }}: "1"
{{- range (include "osvbng-up.links" . | fromJsonArray) }}
{{- if .resource }}
{{ .resource }}: "1"
{{- end }}
{{- end }}
{{- end -}}
