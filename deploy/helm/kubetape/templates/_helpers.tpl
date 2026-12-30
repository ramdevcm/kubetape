{{- define "kubetape.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "kubetape.fullname" -}}
{{- if .Values.fullnameOverride -}}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s" (include "kubetape.name" .) | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}

{{- define "kubetape.labels" -}}
app.kubernetes.io/name: {{ include "kubetape.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" }}
{{- with .Values.commonLabels }}
{{ toYaml . }}
{{- end }}
{{- end -}}

{{- define "kubetape.serviceAccountName" -}}
{{- if .Values.serviceAccount.create -}}
{{- default (printf "%s-agent" (include "kubetape.fullname" .)) .Values.serviceAccount.name -}}
{{- else -}}
{{- default "default" .Values.serviceAccount.name -}}
{{- end -}}
{{- end -}}

{{/*
image ref resolution, in priority order:
  1. component `fullImage` (e.g. "ghcr.io/ramdevcm/kubetape-tox:1.2.3") — used verbatim.
  2. global image.repo single-repo mode: "<registry>/<repo>:<name>" (one repo,
     component name as the tag) when image.singleRepo is true.
  3. default: "<registry>/<repository>/kubetape-<name>:<tag|appVersion>".
args: (list <top> <name> <tag> <fullImage>)
*/}}
{{- define "kubetape.image" -}}
{{- $top := index . 0 -}}
{{- $name := index . 1 -}}
{{- $tag := index . 2 -}}
{{- $full := index . 3 -}}
{{- if $full -}}
{{- $full -}}
{{- else if $top.Values.image.singleRepo -}}
{{- printf "%s/%s:%s" $top.Values.image.registry $top.Values.image.repository $name -}}
{{- else -}}
{{- $t := $tag | default $top.Chart.AppVersion -}}
{{- printf "%s/%s/kubetape-%s:%s" $top.Values.image.registry $top.Values.image.repository $name $t -}}
{{- end -}}
{{- end -}}

{{- define "kubetape.toxName" -}}{{ printf "%s-tox" (include "kubetape.fullname" .) }}{{- end -}}
{{- define "kubetape.agentName" -}}{{ printf "%s-agent" (include "kubetape.fullname" .) }}{{- end -}}

{{/* Capabilities the agent container is granted. NET_ADMIN is appended only for the packet engine. */}}
{{- define "kubetape.agentCaps" -}}
{{- $caps := .Values.agent.capabilities -}}
{{- if .Values.agent.packetCapture.enabled -}}
{{- $caps = append $caps "NET_ADMIN" | uniq -}}
{{- end -}}
{{- toYaml $caps -}}
{{- end -}}
