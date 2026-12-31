{{/* The preview sets an explicit primary pool even for an opaque DSN. A positive
     option wins over pool_max_conns (internal/pgdoc.applyPoolOptions). */}}
{{- define "proxcloud.haPoolEnv" -}}
{{- $api := .Values.api -}}
{{- $pool := 20 -}}
{{- $explicit := false -}}
{{- $timeout := false -}}
{{- range $api.extraEnv -}}
  {{- if eq .name "PROXCLOUD_DB_PEER_TIMEOUT" -}}
    {{- $timeout = true -}}
  {{- else if eq .name "PROXCLOUD_DB_MAX_CONNS" -}}
    {{- if or $explicit (hasKey . "valueFrom") (not (typeIs "string" .value)) (not (regexMatch `^[1-9][0-9]{0,3}$|^10000$` .value)) -}}
      {{- fail "HA preview: set PROXCLOUD_DB_MAX_CONNS once, as a quoted decimal integer from 1 to 10000" -}}
    {{- end -}}
    {{- $pool = atoi .value -}}
    {{- $explicit = true -}}
  {{- end -}}
{{- end -}}
{{- if .Values.cnpg.enabled -}}
  {{- $cap := (.Values.cnpg.parameters | default dict).max_connections -}}
  {{- if not (and (typeIs "string" $cap) (regexMatch `^[1-9][0-9]{0,9}$` $cap)) -}}
    {{- fail "HA preview: cnpg.parameters.max_connections must be a quoted positive decimal integer" -}}
  {{- end -}}
  {{- /* Kubernetes defaults an absent maxSurge to 25%, but explicit zero means zero. */ -}}
  {{- $strategy := $api.strategy | default dict -}}
  {{- $surge := 0 -}}
  {{- if ne $strategy.type "Recreate" -}}
    {{- $raw := ($strategy.rollingUpdate | default dict).maxSurge -}}
    {{- if kindIs "invalid" $raw -}}{{- $raw = "25%" -}}{{- end -}}
    {{- if regexMatch `^[0-9]{1,10}$` (toJson $raw) -}}
      {{- $surge = int64 $raw -}}
    {{- else if and (typeIs "string" $raw) (regexMatch `^[0-9]{1,9}%$` $raw) -}}
      {{- $surge = div (add (mul $api.replicas (atoi (trimSuffix "%" $raw))) 99) 100 -}}
    {{- else -}}
      {{- fail "HA preview: api.strategy.rollingUpdate.maxSurge must be an integer or percentage" -}}
    {{- end -}}
  {{- end -}}
  {{- /* One primary. Each API pod also has 8 ordinary, 8 Vault request, 8 DNS and 4 shared lock slots. */ -}}
  {{- $apiDemand := mul (add $api.replicas $surge) (add $pool 28) -}}
  {{- $issuer := 0 -}}
  {{- with .Values.keycloakx -}}
    {{- if .enabled -}}
      {{- $args := .args | default list -}}
      {{- if or .autoscaling.enabled (not (has "--db-pool-max-size=30" $args)) (not (has "--spi-connections-jpa--quarkus--async-commit=false" $args)) -}}
        {{- fail "HA preview: keep the fixed replica count and both keycloakx.args from values-ha.yaml" -}}
      {{- end -}}
      {{- range concat (.command | default list) $args -}}
        {{- if and (regexMatch `^--(db-pool-max-size|spi-connections-jpa--quarkus--async-commit)(=|$)` .) (not (has . (list "--db-pool-max-size=30" "--spi-connections-jpa--quarkus--async-commit=false"))) -}}
          {{- fail "HA preview: conflicting Keycloak pool or commit option" -}}
        {{- end -}}
      {{- end -}}
      {{- $issuer = mul .replicas 30 -}}
    {{- end -}}
  {{- end -}}
  {{- $total := add $apiDemand $issuer -}}
  {{- if gt $total (atoi $cap) -}}
    {{- fail (printf "HA preview: pool ceiling %d (API including locks and surge %d + Keycloak %d) exceeds cnpg.parameters.max_connections %s" $total $apiDemand $issuer $cap) -}}
  {{- end -}}
{{- end -}}
{{- if not $explicit }}
- name: PROXCLOUD_DB_MAX_CONNS
  value: {{ $pool | quote }}
{{- end }}
{{- if not $timeout }}
- name: PROXCLOUD_DB_PEER_TIMEOUT
  value: 10s
{{- end }}
{{- end }}
