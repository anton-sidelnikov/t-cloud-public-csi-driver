{{- define "tcpcsi.backend" -}}
{{- $b := .Values.backend | default "" -}}
{{- if not (has $b (list "evs" "sfsturbo" "gpsfs" "obs")) -}}
{{- fail (printf "backend must be one of evs, sfsturbo, gpsfs or obs, got %q" $b) -}}
{{- end -}}
{{- $b -}}
{{- end -}}

{{- define "tcpcsi.isEVS" -}}
{{- if eq (include "tcpcsi.backend" .) "evs" }}true{{ end -}}
{{- end -}}

{{/* Suffix of the object names; EVS has none, so its objects keep the historical names. */}}
{{- define "tcpcsi.suffix" -}}
{{- if not (include "tcpcsi.isEVS" .) }}-{{ include "tcpcsi.backend" . }}{{ end -}}
{{- end -}}

{{- define "tcpcsi.driverName" -}}
csi.{{ include "tcpcsi.backend" . }}.tcloudpublic.com
{{- end -}}

{{- define "tcpcsi.controllerName" -}}
tcloud-public-csi-controller{{ include "tcpcsi.suffix" . }}
{{- end -}}

{{- define "tcpcsi.nodeName" -}}
tcloud-public-csi-node{{ include "tcpcsi.suffix" . }}
{{- end -}}

{{- define "tcpcsi.controllerSA" -}}
tcloud-public-csi-controller-sa{{ include "tcpcsi.suffix" . }}
{{- end -}}

{{- define "tcpcsi.nodeSA" -}}
tcloud-public-csi-node-sa{{ include "tcpcsi.suffix" . }}
{{- end -}}

{{- define "tcpcsi.image" -}}
{{ .Values.image.repository }}:{{ .Values.image.tag | default .Chart.AppVersion }}
{{- end -}}

{{- define "tcpcsi.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
app.kubernetes.io/name: {{ .Chart.Name }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end -}}

{{- define "tcpcsi.podLabels" -}}
app.kubernetes.io/name: {{ .Chart.Name }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{/*
Environment from the cloud secret. Keys ending with "?" are optional.
Arguments: dict "root" $ "keys" (list ...).
*/}}
{{- define "tcpcsi.secretEnv" -}}
{{- $secret := .root.Values.secret.name -}}
{{- range .keys }}
- name: {{ trimSuffix "?" . }}
  valueFrom:
    secretKeyRef:
      name: {{ $secret }}
      key: {{ trimSuffix "?" . }}
      {{- if hasSuffix "?" . }}
      optional: true
      {{- end }}
{{- end }}
{{- end -}}

{{- define "tcpcsi.passwordKeys" -}}
{{- toJson (list "OS_AUTH_URL" "OS_REGION" "OS_AVAILABILITY_ZONE?" "OS_DOMAIN_NAME?" "OS_USERNAME" "OS_PASSWORD" "OS_PROJECT_ID?" "OS_PROJECT_NAME?") -}}
{{- end -}}

{{/* SFS General Purpose and OBS accept either the password or access keys. */}}
{{- define "tcpcsi.credentialKeys" -}}
{{- toJson (list "OS_AUTH_URL?" "OS_USERNAME?" "OS_PASSWORD?" "OS_ACCESS_KEY?" "OS_SECRET_KEY?" "OS_SECURITY_TOKEN?") -}}
{{- end -}}

{{- define "tcpcsi.projectKeys" -}}
{{- toJson (list "OS_REGION" "OS_AVAILABILITY_ZONE?" "OS_DOMAIN_NAME?" "OS_PROJECT_ID?" "OS_PROJECT_NAME?") -}}
{{- end -}}

{{- define "tcpcsi.controllerEnv" -}}
{{- $b := include "tcpcsi.backend" . -}}
- name: CSI_BACKEND
  value: {{ $b }}
{{- if eq $b "sfsturbo" }}
- name: CSI_REQUEST_TIMEOUT
  value: 10m
{{- include "tcpcsi.secretEnv" (dict "root" . "keys" (list "OS_VPC_ID?" "OS_SUBNET_ID?" "OS_SECURITY_GROUP_ID?")) }}
{{- else if eq $b "gpsfs" }}
{{- include "tcpcsi.secretEnv" (dict "root" . "keys" (append (include "tcpcsi.credentialKeys" . | fromJsonArray) "OS_VPC_ID?")) }}
{{- else if eq $b "obs" }}
{{- include "tcpcsi.secretEnv" (dict "root" . "keys" (append (include "tcpcsi.credentialKeys" . | fromJsonArray) "OS_OBS_ENDPOINT?")) }}
{{- end }}
- name: CSI_ENDPOINT
  value: unix:///csi/csi.sock
- name: CSI_NODE_ID
  value: controller
{{- if has $b (list "evs" "sfsturbo") }}
{{- include "tcpcsi.secretEnv" (dict "root" . "keys" (include "tcpcsi.passwordKeys" . | fromJsonArray)) }}
{{- else }}
{{- include "tcpcsi.secretEnv" (dict "root" . "keys" (include "tcpcsi.projectKeys" . | fromJsonArray)) }}
{{- end }}
{{- with .Values.controller.env }}
{{ toYaml . }}
{{- end }}
{{- end -}}

{{- define "tcpcsi.nodeEnv" -}}
{{- $b := include "tcpcsi.backend" . -}}
- name: CSI_BACKEND
  value: {{ $b }}
{{- if has $b (list "gpsfs" "obs") }}
- name: CSI_MODE
  value: node
{{- end }}
{{- if eq $b "obs" }}
- name: CSI_NAMESPACE
  valueFrom:
    fieldRef:
      fieldPath: metadata.namespace
- name: CSI_POD_NAME
  valueFrom:
    fieldRef:
      fieldPath: metadata.name
{{- if ne .Values.secret.name "tcloud-public-csi-cloud-config" }}
- name: CSI_MOUNTER_SECRET
  value: {{ .Values.secret.name }}
{{- end }}
{{- include "tcpcsi.secretEnv" (dict "root" . "keys" (append (include "tcpcsi.credentialKeys" . | fromJsonArray) "OS_OBS_ENDPOINT?")) }}
{{- end }}
- name: CSI_ENDPOINT
  value: unix:///csi/csi.sock
- name: CSI_NODE_ID
  valueFrom:
    fieldRef:
      fieldPath: spec.nodeName
{{- if has $b (list "evs" "sfsturbo") }}
{{- include "tcpcsi.secretEnv" (dict "root" . "keys" (include "tcpcsi.passwordKeys" . | fromJsonArray)) }}
{{- else if eq $b "gpsfs" }}
{{- include "tcpcsi.secretEnv" (dict "root" . "keys" (list "OS_REGION" "OS_AVAILABILITY_ZONE?")) }}
{{- else }}
{{- include "tcpcsi.secretEnv" (dict "root" . "keys" (include "tcpcsi.projectKeys" . | fromJsonArray)) }}
{{- end }}
{{- with .Values.node.env }}
{{ toYaml . }}
{{- end }}
{{- end -}}

{{/* Arguments shared by the controller sidecars. */}}
{{- define "tcpcsi.sidecarArgs" -}}
- --csi-address=$(ADDRESS)
- --leader-election
- --leader-election-namespace=$(POD_NAMESPACE)
{{- end -}}

{{- define "tcpcsi.sidecarEnv" -}}
- name: ADDRESS
  value: /csi/csi.sock
- name: POD_NAMESPACE
  valueFrom:
    fieldRef:
      fieldPath: metadata.namespace
{{- end -}}
