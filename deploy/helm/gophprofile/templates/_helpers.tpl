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

{{- define "gophprofile.migrateSecretName" -}}
{{- .Values.secret.existingSecret | default (printf "%s-migrate" (include "gophprofile.fullname" .)) -}}
{{- end -}}

{{- define "gophprofile.preDeployHook" -}}
helm.sh/hook: pre-install,pre-upgrade
helm.sh/hook-weight: {{ . | quote }}
helm.sh/hook-delete-policy: before-hook-creation,hook-succeeded
{{- end -}}

{{- define "gophprofile.secretData" -}}
{{- $s := .root.Values.secret -}}
{{- $values := dict
  "DATABASE_DSN" $s.databaseDSN
  "AMQP_URL" $s.amqpURL
  "S3_ACCESS_KEY" $s.s3AccessKey
  "S3_SECRET_KEY" $s.s3SecretKey -}}
{{- if $s.fromDeps.enabled }}
{{- $d := $s.fromDeps -}}
{{- $deps := (lookup "v1" "Secret" $d.namespace $d.secretName).data | default dict -}}
{{- if $deps }}
{{- $raw := dict -}}
{{- $creds := dict -}}
{{- range $k, $v := $deps }}
{{- $_ := set $raw $k (b64dec $v) -}}
{{- $_ := set $creds $k (b64dec $v | urlquery | replace "+" "%20") -}}
{{- end -}}
{{- $defaults := dict
  "DATABASE_DSN" (printf "postgres://%s:%s@%s/%s?sslmode=disable" (index $creds "postgres-user") (index $creds "postgres-password") $d.postgresAddress $d.postgresDatabase)
  "AMQP_URL" (printf "amqp://%s:%s@%s/" (index $creds "rabbitmq-user") (index $creds "rabbitmq-password") $d.rabbitmqAddress)
  "S3_ACCESS_KEY" (index $raw "minio-root-user")
  "S3_SECRET_KEY" (index $raw "minio-root-password") -}}
{{- range $k, $v := $defaults }}{{ if not (index $values $k) }}{{ $_ := set $values $k $v }}{{ end }}{{ end -}}
{{- end }}
{{- end }}
{{- $keys := .keys | default (keys $values) | sortAlpha -}}
{{- range $k := $keys }}
{{- if not (index $values $k) }}
{{- fail (printf "%s is empty: set secret.existingSecret, the secret.* values or secret.fromDeps with an installed gophprofile-deps release" $k) }}
{{- end }}
{{- end }}
{{- range $k := $keys }}
{{ $k }}: {{ index $values $k | b64enc }}
{{- end }}
{{- end -}}

{{- define "gophprofile.podMeta" -}}
labels:
  {{- include "gophprofile.componentLabels" . | nindent 2 }}
annotations:
  checksum/config: {{ include (print .root.Template.BasePath "/configmap.yaml") .root | sha256sum }}
  checksum/secret: {{ include (print .root.Template.BasePath "/secret.yaml") .root | sha256sum }}
{{- end -}}

{{- define "gophprofile.containerBase" -}}
image: {{ include "gophprofile.image" .root }}
imagePullPolicy: {{ .root.Values.image.pullPolicy }}
command: [/app/{{ .component }}]
securityContext:
  {{- toYaml .root.Values.containerSecurityContext | nindent 2 }}
{{- end -}}

{{- define "gophprofile.container" -}}
{{ include "gophprofile.containerBase" . }}
envFrom:
  - configMapRef:
      name: {{ include "gophprofile.fullname" .root }}
  - secretRef:
      name: {{ include "gophprofile.secretName" .root }}
volumeMounts:
  - name: tmp
    mountPath: /tmp
{{- end -}}

{{- define "gophprofile.topologySpread" -}}
{{- $ctx := . -}}
{{- with (index .root.Values .component).topologySpreadConstraints }}
topologySpreadConstraints:
{{- range . }}
  - {{ toYaml . | nindent 4 | trim }}
    labelSelector:
      matchLabels:
        {{- include "gophprofile.selectorLabels" $ctx | nindent 8 }}
    matchLabelKeys: [pod-template-hash]
{{- end }}
{{- end }}
{{- end -}}

{{- define "gophprofile.runtimeEnv" -}}
- name: POD_NAME
  valueFrom:
    fieldRef:
      fieldPath: metadata.name
- name: OTEL_RESOURCE_ATTRIBUTES
  value: k8s.pod.name=$(POD_NAME)
- name: GOMEMLIMIT
{{- with (index .root.Values .component).goMemLimit }}
  value: {{ . | quote }}
{{- else }}
  valueFrom:
    resourceFieldRef:
      resource: limits.memory
{{- end }}
{{- end -}}

{{- define "gophprofile.networkPolicy" -}}
{{- $np := .root.Values.networkPolicy -}}
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: {{ include "gophprofile.componentName" . }}
  labels:
    {{- include "gophprofile.componentLabels" . | nindent 4 }}
  {{- with .annotations }}
  annotations:
    {{- . | nindent 4 }}
  {{- end }}
spec:
  podSelector:
    matchLabels:
      {{- include "gophprofile.selectorLabels" . | nindent 6 }}
  policyTypes: [Ingress, Egress]
  {{- with .ingress }}
  ingress:
    {{- . | nindent 4 }}
  {{- end }}
  egress:
    {{- range $name := .egress }}
    {{- $rule := index $np.egress $name }}
    {{- if and $rule (or (not (hasKey $rule "enabled")) $rule.enabled) }}
    - to:
        {{- toYaml $rule.to | nindent 8 }}
      ports:
        {{- toYaml $rule.ports | nindent 8 }}
    {{- end }}
    {{- end }}
{{- end -}}
