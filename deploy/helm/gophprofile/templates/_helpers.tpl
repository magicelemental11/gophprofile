{{- define "gophprofile.fullname" -}}
{{- if contains .Chart.Name .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name .Chart.Name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}

{{- define "gophprofile.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/part-of: gophprofile
app.kubernetes.io/version: {{ include "gophprofile.imageTag" . | quote }}
app.kubernetes.io/name: {{ .Chart.Name }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "gophprofile.selectorLabels" -}}
app.kubernetes.io/name: {{ .root.Chart.Name }}
app.kubernetes.io/instance: {{ .root.Release.Name }}
app.kubernetes.io/component: {{ .component }}
{{- end -}}

{{- define "gophprofile.componentLabels" -}}
{{ include "gophprofile.labels" .root }}
app.kubernetes.io/component: {{ .component }}
{{- end -}}

{{- define "gophprofile.componentName" -}}
{{- printf "%s-%s" (include "gophprofile.fullname" .root) .component -}}
{{- end -}}

{{- define "gophprofile.imageTag" -}}
{{- .Values.image.tag | default .Chart.AppVersion -}}
{{- end -}}

{{- define "gophprofile.image" -}}
{{- printf "%s:%s" .Values.image.repository (include "gophprofile.imageTag" .) -}}
{{- end -}}

{{- define "gophprofile.secretName" -}}
{{- .Values.secret.existingSecret | default (include "gophprofile.fullname" .) -}}
{{- end -}}

{{- define "gophprofile.podMeta" -}}
labels:
  {{- include "gophprofile.componentLabels" . | nindent 2 }}
annotations:
  checksum/config: {{ include (print .root.Template.BasePath "/configmap.yaml") .root | sha256sum }}
  checksum/secret: {{ include (print .root.Template.BasePath "/secret.yaml") .root | sha256sum }}
{{- end -}}

{{- define "gophprofile.container" -}}
image: {{ include "gophprofile.image" .root }}
imagePullPolicy: {{ .root.Values.image.pullPolicy }}
command: [/app/{{ .component }}]
securityContext:
  {{- toYaml .root.Values.containerSecurityContext | nindent 2 }}
envFrom:
  - configMapRef:
      name: {{ include "gophprofile.fullname" .root }}
  - secretRef:
      name: {{ include "gophprofile.secretName" .root }}
volumeMounts:
  - name: tmp
    mountPath: /tmp
{{- end -}}
