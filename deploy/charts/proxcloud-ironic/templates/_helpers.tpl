{{- define "proxcloud-ironic.name" -}}
{{- $name := printf "%s-ironic" .Release.Name -}}
{{- if gt (len $name) 49 -}}
{{- printf "%s-%s" (trunc 40 $name | trimSuffix "-") (sha256sum $name | trunc 8) -}}
{{- else -}}
{{- $name -}}
{{- end -}}
{{- end -}}

{{- define "proxcloud-ironic.labels" -}}
app.kubernetes.io/name: proxcloud-ironic
app.kubernetes.io/instance: {{ .Release.Name | quote }}
{{- end -}}

{{- define "proxcloud-ironic.image" -}}
quay.io/metal3-io/ironic@sha256:388c1420dcde9b7bbcb1a7ec8ce8803720becf125cc8db4b160ba9bfca67fbb6
{{- end -}}

{{- /* Convert IPv4 CIDR to a half-open integer range for preflight checks. */ -}}
{{- define "proxcloud-ironic.range" -}}
{{- $parts := splitList "/" . -}}
{{- $address := 0 -}}
{{- range splitList "." (first $parts) -}}
  {{- $address = add (mul $address 256) (int .) -}}
{{- end -}}
{{- $size := 1 -}}
{{- range until (int (sub 32 (int (last $parts)))) -}}
  {{- $size = mul $size 2 -}}
{{- end -}}
{{- $start := mul (div $address $size) $size -}}
{{- list $start (add $start $size) | toJson -}}
{{- end -}}

{{- define "proxcloud-ironic.validate" -}}
{{- range $kind, $entries := dict "existingSecrets" .Values.existingSecrets "existingClaims" .Values.existingClaims -}}
  {{- range $key, $value := $entries -}}
    {{- if not (regexMatch `^[a-z0-9]([a-z0-9.-]*[a-z0-9])?$` $value) -}}
      {{- fail (printf "%s.%s must name an existing resource" $kind $key) -}}
    {{- end -}}
  {{- end -}}
{{- end -}}
{{- $claims := values .Values.existingClaims -}}
{{- if ne (len (uniq $claims)) (len $claims) -}}
  {{- fail "Ironic database, media and source artifacts must use separate existing PVCs" -}}
{{- end -}}
{{- $origins := list -}}
{{- range $key, $value := .Values.endpoints -}}
  {{- if not (regexMatch `^https://[A-Za-z0-9.-]+(:[0-9]{1,5})?$` $value) -}}
    {{- fail (printf "endpoints.%s must be a private HTTPS origin" $key) -}}
  {{- end -}}
  {{- $origins = append $origins (lower $value) -}}
{{- end -}}
{{- if ne (len (uniq $origins)) (len $origins) -}}
  {{- fail "Ironic listeners must use distinct HTTPS origins" -}}
{{- end -}}
{{- $networks := .Values.networks -}}
{{- if not $networks.hosts -}}
  {{- $networks = omit $networks "hosts" -}}
{{- end -}}
{{- if .Values.isoServer.cidr -}}
  {{- $networks = merge (dict "isoServer" .Values.isoServer.cidr) $networks -}}
  {{- if or (lt (int .Values.isoServer.port) 1) (gt (int .Values.isoServer.port) 65535) -}}
    {{- fail "isoServer.port must be a TCP port" -}}
  {{- end -}}
{{- end -}}
{{- range $key, $value := $networks -}}
  {{- if not (regexMatch `^((25[0-5]|2[0-4][0-9]|1[0-9]{2}|[1-9]?[0-9])\.){3}(25[0-5]|2[0-4][0-9]|1[0-9]{2}|[1-9]?[0-9])/([1-9]|[12][0-9]|3[0-2])$` $value) -}}
    {{- fail (printf "networks.%s must be an explicit non-/0 IPv4 CIDR" $key) -}}
  {{- end -}}
{{- end -}}
{{- $sides := list .Values.networks.portalProxy .Values.networks.install .Values.networks.bmc -}}
{{- range $i, $cidr := $sides -}}
  {{- $a := include "proxcloud-ironic.range" $cidr | fromJsonArray -}}
  {{- range $j, $other := $sides -}}
    {{- if lt $i $j -}}
      {{- $b := include "proxcloud-ironic.range" $other | fromJsonArray -}}
      {{- if and (lt (index $a 0) (index $b 1)) (lt (index $b 0) (index $a 1)) -}}
        {{- fail "portal, install and BMC CIDRs must be non-overlapping" -}}
      {{- end -}}
    {{- end -}}
  {{- end -}}
{{- end -}}
{{- range $key, $value := .Values.ipa -}}
  {{- if not (regexMatch `^[a-f0-9]{64}$` $value) -}}
    {{- fail (printf "ipa.%s must contain a verified SHA-256" $key) -}}
  {{- end -}}
{{- end -}}
{{- end -}}

{{- define "proxcloud-ironic.security" -}}
runAsNonRoot: true
runAsUser: 997
runAsGroup: 994
readOnlyRootFilesystem: true
allowPrivilegeEscalation: false
capabilities:
  drop: [ALL]
{{- end -}}
