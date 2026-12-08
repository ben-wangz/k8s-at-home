{{- define "openmausbot.labels" -}}
{{- include "common.labels.standard" (dict "customLabels" .Values.commonLabels "context" .) -}}
{{- end -}}

{{- define "openmausbot.sshName" -}}
{{- printf "%s-ssh" (include "common.names.fullname" . | trunc 59 | trimSuffix "-") -}}
{{- end -}}

{{- define "openmausbot.sshValues" -}}
{{- $serverSSH := .Values.server.ssh -}}
{{- $legacySSH := .Values.ssh -}}
{{- if and $serverSSH $legacySSH -}}
{{- fail "Configure only one of server.ssh and the legacy top-level ssh values" -}}
{{- end -}}
{{- $ssh := coalesce $serverSSH $legacySSH (dict) -}}
{{- if and $ssh (not (kindIs "map" $ssh)) -}}
{{- fail "server.ssh must be a map" -}}
{{- end -}}
{{- mergeOverwrite (dict "enabled" false "authorizedKeys" (list)) ($ssh | default dict) | toYaml -}}
{{- end -}}

{{- define "openmausbot.sshAuthorizedKeys" -}}
{{- $keys := .authorizedKeys -}}
{{- if not (kindIs "slice" $keys) -}}
{{- fail "server.ssh.authorizedKeys must be a list of public keys" -}}
{{- end -}}
{{- if eq (empty .existingSecret) (empty $keys) -}}
{{- fail "server.ssh.enabled requires exactly one of server.ssh.existingSecret or server.ssh.authorizedKeys" -}}
{{- end -}}
{{- range $key := $keys -}}
{{- if or (not (kindIs "string" $key)) (not (trim $key)) (contains "\n" $key) (contains "\r" $key) -}}
{{- fail "server.ssh.authorizedKeys entries must be non-empty single-line strings" -}}
{{- end -}}
{{- end -}}
{{- if $keys -}}
{{- printf "%s\n" (join "\n" $keys) -}}
{{- end -}}
{{- end -}}

{{- define "openmausbot.selectorLabels" -}}
{{- include "common.labels.matchLabels" (dict "customLabels" .Values.commonLabels "context" .) -}}
{{- end -}}

{{- define "openmausbot.extraEnvFrom" -}}
{{- if or .component.extraEnvVarsCM .component.extraEnvVarsSecret -}}
envFrom:
  {{- with .component.extraEnvVarsCM }}
  - configMapRef:
      name: {{ include "common.tplvalues.render" (dict "value" . "context" $.context) | quote }}
  {{- end }}
  {{- with .component.extraEnvVarsSecret }}
  - secretRef:
      name: {{ include "common.tplvalues.render" (dict "value" . "context" $.context) | quote }}
  {{- end }}
{{- end -}}
{{- end -}}

{{- define "openmausbot.magpieSecurityContext" -}}
runAsUser: 65532
runAsGroup: 65532
allowPrivilegeEscalation: false
capabilities:
  drop: ["ALL"]
{{- end -}}

{{- define "openmausbot.magpieEnvironment" -}}
- name: MAGPIE_ADDR
  value: "127.0.0.1:3425"
- name: XDG_CONFIG_HOME
  value: /config
- name: XDG_CACHE_HOME
  value: /config/cache
- name: DO_NOT_TRACK
  value: "1"
{{- end -}}

{{- define "openmausbot.magpieContainer" -}}
image: {{ include "common.images.image" (dict "imageRoot" .Values.magpie.image "global" .Values.global) | quote }}
imagePullPolicy: {{ .Values.magpie.image.pullPolicy }}
securityContext:
  {{- include "openmausbot.magpieSecurityContext" . | nindent 2 }}
resources:
  {{- toYaml .Values.magpie.resources | nindent 2 }}
{{- end -}}
