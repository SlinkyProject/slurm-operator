{{- /*
SPDX-FileCopyrightText: Copyright (C) SchedMD LLC.
SPDX-License-Identifier: Apache-2.0
*/}}

{{/*
Expand the name of the chart.
*/}}
{{- define "slurm.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Create a default fully qualified app name.
We truncate at 63 chars because some Kubernetes name fields are limited to this (by the DNS naming spec).
If release name contains chart name it will be used as a full name.
*/}}
{{- define "slurm.fullname" -}}
{{- if .Values.fullnameOverride }}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- $name := default .Chart.Name .Values.nameOverride }}
{{- if contains $name .Release.Name }}
{{- .Release.Name | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}
{{- end }}

{{/*
Create chart name and version as used by the chart label.
*/}}
{{- define "slurm.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Allow the release namespace to be overridden
*/}}
{{- define "slurm.namespace" -}}
{{- default .Release.Namespace .Values.namespaceOverride }}
{{- end }}

{{/*
Common labels
*/}}
{{- define "slurm.labels" -}}
helm.sh/chart: {{ include "slurm.chart" . }}
app.kubernetes.io/part-of: slurm
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{/*
Default Slurm account IDs for upgrades that reuse values from older charts.
*/}}
{{- define "slurm.slurmUser" -}}
{{- mergeOverwrite (dict "uid" 401 "gid" 401) (.Values.slurmUser | default dict) | toYaml -}}
{{- end -}}

{{/*
Format image reference from image object.
*/}}
{{- define "slurm.format-image" -}}
{{- if kindIs "string" . -}}
  {{- $image := required "image is required" . -}}
  {{- printf $image | toString -}}
{{- else -}}
  {{- $repository := required "image repository is required" .repository -}}
  {{- if .digest -}}
    {{- $digest := required "image digest is required" .digest -}}
    {{- printf "%s@%s" $repository $digest | toString -}}
  {{- else -}}
    {{- $tag := required "image tag is required" .tag -}}
    {{- printf "%s:%s" $repository $tag | toString -}}
  {{- end -}}
{{- end -}}
{{- end -}}

{{/*
Format container object.
*/}}
{{- define "slurm.format-container" -}}
{{- $container := omit . "image" -}}
{{- $_ := set $container "image" (include "slurm.format-image" .image) -}}
{{ toYaml $container }}
{{- end -}}

{{/*
Default a helper container's image and pull policy to its main container's,
avoiding an extra image pull. An unset image reuses the main image. A partial
image inherits what it leaves unset from the main image: the repository when
it sets none (e.g. only a tag), and the tag and digest when it sets neither
(e.g. only a mirror repository). A string main image has no parts to inherit,
so a partial image fails and must be set in full.
Usage: include "slurm.inherit-image" (dict "container" $helper "main" $main)
*/}}
{{- define "slurm.inherit-image" -}}
{{- $container := .container -}}
{{- $main := .main -}}
{{- $image := get $container "image" -}}
{{- if not $image -}}
  {{- $_ := set $container "image" $main.image -}}
{{- else if kindIs "map" $image -}}
  {{- $mainImage := $main.image -}}
  {{- $partial := or (not $image.repository) (and (not $image.tag) (not $image.digest)) -}}
  {{- if and $partial (kindIs "string" $mainImage) -}}
    {{- fail (printf "a partial image cannot inherit from the string image %q; set the repository and the tag or digest" $mainImage) -}}
  {{- end -}}
  {{- $image = deepCopy $image -}}
  {{- if not $image.repository -}}
    {{- $_ := set $image "repository" $mainImage.repository -}}
  {{- end -}}
  {{- if and (not $image.tag) (not $image.digest) -}}
    {{- $_ := set $image "tag" $mainImage.tag -}}
    {{- $_ := set $image "digest" $mainImage.digest -}}
  {{- end -}}
  {{- $_ := set $container "image" $image -}}
{{- end -}}
{{- $_ := set $container "imagePullPolicy" (get $container "imagePullPolicy" | default $main.imagePullPolicy) -}}
{{- end -}}

{{/*
Format pod template object.
*/}}
{{- define "slurm.format-podTemplate" -}}
{{- with . -}}
template:
  {{- include "slurm.format-metadata" . | nindent 2 -}}
  {{- include "slurm.format-podSpec" . | nindent 2 -}}
{{- end -}}
{{- end -}}

{{/*
Format pod metadata object.
*/}}
{{- define "slurm.format-metadata" -}}
{{- with .metadata -}}
metadata:
  {{- toYaml . | nindent 2 }}
{{- end -}}
{{- end -}}

{{/*
Format pod spec object.
*/}}
{{- define "slurm.format-podSpec" -}}
{{- with .spec -}}
spec:
  {{- toYaml . | nindent 2 }}
{{- end -}}
{{- end -}}

{{/*
Converts a list to a key value CSV.
Ref: https://github.com/helm/helm/issues/9379
*/}}
{{- define "slurm._toList" -}}
{{- $items := list -}}
{{- range $key, $val := . -}}
  {{- if $val -}}
    {{- $items = append $items (printf "%s=%s" $key (join "," $val)) -}}
  {{- end -}}
{{- end -}}
{{- join ";" $items -}}
{{- end -}}

{{/*
Parse resources object and convert units.
Ref: https://github.com/helm/helm/issues/11376#issuecomment-1256831105
*/}}
{{- define "slurm.resource-quantity" -}}
{{- $value := . -}}
{{- $unit := 1.0 -}}
{{- if typeIs "string" . -}}
  {{- $base2 := dict "Ki" 0x1p10 "Mi" 0x1p20 "Gi" 0x1p30 "Ti" 0x1p40 "Pi" 0x1p50 "Ei" 0x1p60 -}}
  {{- $base10 := dict "m" 1e-3 "k" 1e3 "M" 1e6 "G" 1e9 "T" 1e12 "P" 1e15 "E" 1e18 -}}
  {{- range $k, $v := merge $base2 $base10 -}}
    {{- if hasSuffix $k $ -}}
      {{- $value = trimSuffix $k $ -}}
      {{- $unit = $v -}}
    {{- end -}}
  {{- end -}}
{{- end -}}
{{- mulf (float64 $value) $unit -}}
{{- end -}}

{{/*
ToYaml dict after handling storageClassName.
Ref: https://github.com/helm/helm/issues/2600
*/}}
{{- define "slurm.toYaml-set-storageClassName" -}}
{{- $out := . | default dict -}}
{{ $storageClassName := dig "storageClassName" nil $out }}
{{- if or (eq $storageClassName "") (eq $storageClassName "-") -}}
  {{- $_ := set $out "storageClassName" "" -}}
{{- else if $storageClassName }}
  {{- $_ := set $out "storageClassName" $storageClassName -}}
{{- else }}
  {{- $out = omit $out "storageClassName" -}}
{{- end }}
{{- toYaml $out -}}
{{- end -}}

{{/*
Allow the PriorityClassName to be overridden.
*/}}
{{- define "slurm.priorityClassName" -}}
{{- if .Values.priorityClass.enabled }}
{{- default "slurm-priority-critical" .Values.priorityClass.name }}
{{- else }}
{{- print "" }}
{{- end }}
{{- end }}
