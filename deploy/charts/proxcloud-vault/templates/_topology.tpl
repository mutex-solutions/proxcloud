{{/* Each HA stage adds a fixed singleton StatefulSet, never resizes a data set. */}}
{{- define "vault.memberCount" -}}
{{- if eq .Values.haStage "complete" -}}3{{- else if eq .Values.haStage "join-one" -}}2{{- else -}}1{{- end -}}
{{- end -}}

{{- define "vault.memberName" -}}
bao-{{ .id }}{{ if .index }}-peer-{{ .index }}{{ end }}
{{- end -}}

{{/* Raft claim template and mount. Slot 0 keeps the first names. */}}
{{- define "vault.dataName" -}}
raft{{ if eq (int .Values.replicas) 3 }}-bao-{{ .Values.installationID }}-ha{{ end }}{{ with int64 .Values.dataSlot }}-r{{ . }}{{ end }}
{{- end -}}

{{- define "vault.serverLabels" -}}
{{- dict "app" (ternary "proxcloud-vault-ha" "proxcloud-vault" (eq (int .Values.replicas) 3)) "installation" .Values.installationID | toJson -}}
{{- end -}}

{{- define "vault.service" -}}
bao-{{ .Values.installationID }}{{ if eq (int .Values.replicas) 3 }}-ha{{ end }}
{{- end -}}

{{- define "vault.edgeLabels" -}}
{{- dict "app" (ternary "proxcloud-vault-ha-edge" "proxcloud-vault-edge" (eq (int .Values.replicas) 3)) "installation" .Values.installationID | toJson -}}
{{- end -}}

{{- define "vault.memberHost" -}}
{{- include "vault.memberName" . }}-{{ .index }}.{{ .service }}.vault.svc
{{- end -}}

{{/* The zone label names the Proxmox host: two machines can be on one host. */}}
{{- define "vault.apart" -}}
podAntiAffinity:
  requiredDuringSchedulingIgnoredDuringExecution:
    - labelSelector: {matchLabels: {{ . }}}
      topologyKey: kubernetes.io/hostname
    - labelSelector: {matchLabels: {{ . }}}
      topologyKey: topology.kubernetes.io/zone
{{- end -}}
