{{- define "registry-hub.containerResources" -}}
{{- if .config.resources -}}
  {{- toYaml .config.resources -}}
{{- else if ne .config.resourcesPreset "none" -}}
  {{- $resources := include "common.resources.preset" (dict "type" .config.resourcesPreset) | fromYaml -}}
  {{- if .omitEphemeralStorage -}}
    {{- $_ := unset $resources.requests "ephemeral-storage" -}}
    {{- $_ := unset $resources.limits "ephemeral-storage" -}}
  {{- end -}}
  {{- toYaml $resources -}}
{{- end -}}
{{- end -}}

{{- define "registry-hub.backendResources" -}}
{{- $temporaryData := or
  (eq .Values.storage.backend "s3")
  (not .Values.backend.persistence.enabled)
  (and (eq .Values.storage.state.backend "sqlite") (not .Values.storage.state.sqlite.enabled)) -}}
{{- include "registry-hub.containerResources" (dict "config" .Values.backend "omitEphemeralStorage" $temporaryData) -}}
{{- end -}}

{{- define "registry-hub.registryResources" -}}
{{- $temporaryData := and (eq .Values.registry.storage.type "filesystem") (not .Values.registry.storage.filesystem.enabled) -}}
{{- include "registry-hub.containerResources" (dict "config" .Values.registry "omitEphemeralStorage" $temporaryData) -}}
{{- end -}}

{{- define "registry-hub.gcResourcesJSON" -}}
{{- $resources := include "registry-hub.containerResources" (dict "config" .Values.gc) | fromYaml -}}
{{- $normalized := dict -}}
{{- range $field, $quantities := $resources -}}
  {{- if not (has $field (list "requests" "limits")) -}}
    {{- fail "gc.resources accepts only requests and limits" -}}
  {{- end -}}
  {{- $values := dict -}}
  {{- range $name, $quantity := $quantities -}}
    {{- $_ := set $values $name (toString $quantity) -}}
  {{- end -}}
  {{- $_ := set $normalized $field $values -}}
{{- end -}}
{{- mustToJson $normalized -}}
{{- end -}}
