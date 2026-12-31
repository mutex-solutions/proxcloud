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

{{/* server.json of one voter. The pod template has its checksum: a change of it needs a restart.
     Without max_lease_ttl OpenBao cuts every application login to 32 days; one can be asked for 365. */}}
{{- define "vault.serverConfig" -}}
{{- $id := .root.Values.installationID }}
{{- $i := .index }}
{{- $service := include "vault.service" .root }}
{{- $name := include "vault.memberName" (dict "id" $id "index" $i) }}
{{- $host := include "vault.memberHost" (dict "id" $id "index" $i "service" $service) }}
{
  "ui": {{ .root.Values.ui.enabled }},
  "disable_mlock": true,
  "max_lease_ttl": "8760h",
  "api_addr": "https://{{ $host }}:8200",
  "cluster_addr": "https://{{ $host }}:8201",
  "storage": {"raft": {"path": "/data", "node_id": "{{ $name }}-{{ $i }}"{{ if gt $i 0 }},
    {{- $join := list }}
    {{- range $j := until 3 }}{{ if ne $j $i }}
      {{- $h := include "vault.memberHost" (dict "id" $id "index" $j "service" $service) }}
      {{- $join = append $join (dict "leader_api_addr" (printf "https://%s:8200" $h) "leader_tls_servername" $h "leader_ca_cert_file" "/tls/ca.crt") }}
    {{- end }}{{ end }}
    "retry_join": {{ $join | toJson }}{{ end }}}},
  "listener": [{"tcp": {
    "address": "0.0.0.0:8200", "cluster_address": "0.0.0.0:8201",
    "tls_min_version": "tls12",
    "tls_cert_file": "/tls/tls.crt", "tls_key_file": "/tls/tls.key"
  }}],
  "seal": [{"static": {
    "current_key_id": {{ .root.Values.sealID | toJson }},
    "current_key": "file:///seal/current.key"
  }}],
  "audit": [{"file": {"to-stdout": {"description": "container log", "options": {"file_path": "stdout", "log_raw": "false"}}}}]
}
{{- end -}}
