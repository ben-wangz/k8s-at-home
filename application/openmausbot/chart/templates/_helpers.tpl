{{- define "openmausbot.labels" -}}
{{- include "common.labels.standard" (dict "customLabels" .Values.commonLabels "context" .) -}}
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
