{{- define "vault.privateEdge" -}}
{{- $service := include "vault.service" . }}
{{- $host := include "vault.memberHost" (dict "id" .Values.installationID "index" 0 "service" $service) }}
global
  log stdout format raw local0
  maxconn 512
  ssl-load-extra-files key

defaults
  mode http
  log global
  retries 0
  timeout http-request 10s
  timeout http-keep-alive 10s
  timeout connect 5s
  timeout client 20s
  timeout server 20s
  option disable-h2-upgrade

resolvers cluster
  parse-resolv-conf
  hold valid 5s

frontend private
  bind :9445 ssl crt /tls/server.pem ca-file /tls/client-ca.crt verify required ssl-min-ver TLSv1.2 strict-sni alpn http/1.1
  log-format '{"route":"%[var(txn.route)]","status":%ST}'
  http-request set-var(txn.route) str(refused)
  http-request deny unless { src {{ join " " .Values.portalSources }} }
  http-request deny unless { ssl_fc_sni -i {{ .Values.privateHost }} } { req.fhdr_cnt(host) eq 1 } { req.fhdr(host) -i {{ .Values.privateHost }}:9445 }
  {{- if .Values.ui.enabled }}
  acl ui url_reg ^/ui/([A-Za-z0-9_-][A-Za-z0-9._-]*(/[A-Za-z0-9_-][A-Za-z0-9._-]*)*)?$
  http-request return status 404 unless { url_beg /v1/ } or ui { method GET }
  http-request deny deny_status 400 if ui { req.fhdr_cnt(X-Vault-Token) gt 0 }
  http-request deny deny_status 400 if ui { req.hdr_val(content-length) gt 0 }
  {{- else }}
  http-request return status 404 unless { url_beg /v1/ }
  {{- end }}
  http-request deny deny_status 400 if { req.fhdr(transfer-encoding) -m found } or { req.fhdr(upgrade) -m found }
  acl snapshot url -m str /v1/sys/storage/raft/snapshot
  http-request deny deny_status 413 if !snapshot { req.hdr_val(content-length) gt 131072 }
  http-request deny deny_status 413 if snapshot { req.hdr_val(content-length) gt {{ mul .Values.sizeGiB 1073741824 }} }
  http-request deny deny_status 400 if snapshot { method POST } !{ req.hdr_val(content-length) gt 0 }
  http-request deny deny_status 400 if snapshot { method GET } { req.hdr_val(content-length) gt 0 }
  acl health url -m str /v1/sys/health
  acl role_login url -m str /v1/auth/approle/login
  acl signin_start url -m str /v1/auth/oidc/oidc/auth_url
  acl signin_callback url_reg ^/v1/auth/oidc/oidc/callback[?][A-Za-z0-9._~%=&+-]+$
  http-request deny deny_status 400 unless {{ if .Values.ui.enabled }}ui or {{ end }}health or role_login or signin_start or signin_callback or { req.fhdr_cnt(X-Vault-Token) eq 1 }
  http-request deny deny_status 400 if role_login { req.fhdr_cnt(X-Vault-Token) gt 0 }
  http-request deny deny_status 400 if signin_start { req.fhdr_cnt(X-Vault-Token) gt 0 }
  http-request deny deny_status 400 if signin_callback { req.fhdr_cnt(X-Vault-Token) gt 0 }
  http-request deny deny_status 400 if role_login !{ req.hdr_val(content-length) gt 0 }
  http-request deny deny_status 400 if health { req.fhdr_cnt(X-Vault-Token) gt 0 }
  http-request deny deny_status 400 if health { req.hdr_val(content-length) gt 0 }
  http-request deny deny_status 400 if { req.fhdr(X-Vault-Wrap-TTL) -m found } or { req.fhdr(X-Vault-Policy-Override) -m found }
  http-request del-header Forwarded
  http-request del-header X-Forwarded-For
  http-request del-header X-Forwarded-Host
  http-request del-header X-Real-IP
  http-request del-header Authorization
  acl root_scope req.fhdr_cnt(X-Vault-Namespace) eq 0
  acl child_scope req.fhdr_cnt(X-Vault-Namespace) eq 1
  acl child_name req.fhdr(X-Vault-Namespace) -m reg ^p-[0-9a-f]{24}-[0-9a-f]{24}$
  acl scope_policy url_reg ^/v1/sys/policies/acl/pc-(kv-(read|write|restore|admin|cli-(read|write))|transit-(read|write|admin|manage))$
  acl scope_role url_reg ^/v1/auth/token/roles/pc-(kv-(read|write|restore|admin|cli-(read|write))|transit-(read|write|admin|manage))$
  acl scope_issue url_reg ^/v1/auth/token/create/pc-(kv-(read|write|restore|admin|cli-(read|write))|transit-(read|write|admin|manage))$
  acl revoke_self url -m str /v1/auth/token/revoke-self
  http-request set-var(txn.route) str(role-login) if root_scope role_login { method POST }
  http-request set-var(txn.route) str(scope-policy) if child_scope child_name scope_policy { method GET POST }
  http-request set-var(txn.route) str(scope-role) if child_scope child_name scope_role { method GET POST }
  http-request set-var(txn.route) str(scope-issue) if child_scope child_name scope_issue { method POST }
  acl app_mount url -m str /v1/sys/auth
  acl app_enable url -m str /v1/sys/auth/approle /v1/sys/auth/oidc
  acl app_config url_reg ^/v1/(sys/policies/acl|auth/approle/role)/pc-app-[0-9a-f]{24}$
  acl app_id url_reg ^/v1/auth/approle/role/pc-app-[0-9a-f]{24}/role-id$
  acl app_credential url_reg ^/v1/auth/approle/role/pc-app-[0-9a-f]{24}/(secret-id|secret-id-accessor/(lookup|destroy))$
  acl signin_config url -m str /v1/auth/oidc/config
  acl signin_role url -m str /v1/auth/oidc/role/reader /v1/auth/oidc/role/writer
  acl app_revoke url -m str /v1/auth/token/revoke-accessor
  http-request set-var(txn.route) str(app-mount) if child_scope child_name app_mount { method GET }
  http-request set-var(txn.route) str(app-enable) if child_scope child_name app_enable { method POST }
  http-request set-var(txn.route) str(app-config) if child_scope child_name app_config { method GET POST DELETE }
  http-request set-var(txn.route) str(app-id) if child_scope child_name app_id { method GET }
  http-request set-var(txn.route) str(app-credential) if child_scope child_name app_credential { method POST }
  http-request set-var(txn.route) str(app-login) if child_scope child_name role_login { method POST }
  http-request set-var(txn.route) str(signin-config) if child_scope child_name signin_config { method GET POST }
  http-request set-var(txn.route) str(signin-role) if child_scope child_name signin_role { method GET POST DELETE }
  http-request set-var(txn.route) str(signin-start) if child_scope child_name signin_start { method POST }
  http-request set-var(txn.route) str(signin-callback) if child_scope child_name signin_callback { method GET }
  http-request set-var(txn.route) str(app-revoke) if child_scope child_name app_revoke { method POST }
  http-request set-var(txn.route) str(revoke-self) if root_scope revoke_self { method POST }
  http-request set-var(txn.route) str(revoke-self) if child_scope child_name revoke_self { method POST }
  acl namespaces url_reg ^/v1/sys/namespaces/p-[0-9a-f]{24}-[0-9a-f]{24}$
  acl evidence_read url -m str /v1/sys/audit /v1/sys/policies/acl/pc-vault-break-glass /v1/auth/approle/role/pc-vault-break-glass /v1/auth/approle/role/pc-vault-break-glass/role-id
  acl evidence_lookup url -m str /v1/auth/approle/role/pc-vault-break-glass/secret-id/lookup
  acl control_kv url -m str /v1/pc-vault-control-kv/data/canary?version=1
  acl control_transit url -m str /v1/pc-vault-control-transit/encrypt/canary /v1/pc-vault-control-transit/decrypt/canary
  acl service_ids url_reg ^/v1/auth/approle/role/pc-vault-(provisioner|evidence|snapshot-reader)/secret-id[?]list=true$
  acl service_rotate url_reg ^/v1/auth/approle/role/pc-vault-(provisioner|evidence|snapshot-reader)/(custom-secret-id|secret-id/lookup|secret-id-accessor/destroy)$
  acl membership url -m str /v1/sys/storage/raft/configuration /v1/sys/storage/raft/autopilot/state
  acl step_down url -m str /v1/sys/step-down
  acl engine url_reg ^/v1/(sys/mounts/(secret|transit)|secret/config|transit/config/keys)$
  acl empty_inventory url -m str /v1/secret/metadata?list=true /v1/transit/keys?list=true
  acl nested_inventory url_reg ^/v1/secret/metadata/[A-Za-z0-9_-][A-Za-z0-9._-]{0,63}(/[A-Za-z0-9_-][A-Za-z0-9._-]{0,63}){0,6}[?]list=true$
  acl kv url_reg ^/v1/secret/data/[A-Za-z0-9_-][A-Za-z0-9._-]{0,63}(/[A-Za-z0-9_-][A-Za-z0-9._-]{0,63}){0,7}$
  acl kv_history url_reg ^/v1/secret/data/[A-Za-z0-9_-][A-Za-z0-9._-]{0,63}(/[A-Za-z0-9_-][A-Za-z0-9._-]{0,63}){0,7}[?]version=[1-9][0-9]{0,19}$
  acl kv_metadata url_reg ^/v1/secret/metadata/[A-Za-z0-9_-][A-Za-z0-9._-]{0,63}(/[A-Za-z0-9_-][A-Za-z0-9._-]{0,63}){0,7}$
  acl kv_destroy url_reg ^/v1/secret/destroy/[A-Za-z0-9_-][A-Za-z0-9._-]{0,63}(/[A-Za-z0-9_-][A-Za-z0-9._-]{0,63}){0,7}$
  acl kv_visibility url_reg ^/v1/secret/(delete|undelete)/[A-Za-z0-9_-][A-Za-z0-9._-]{0,63}(/[A-Za-z0-9_-][A-Za-z0-9._-]{0,63}){0,7}$
  acl key url_reg ^/v1/transit/keys/[A-Za-z0-9_-][A-Za-z0-9._-]{0,63}$
  acl key_action url_reg ^/v1/transit/keys/[A-Za-z0-9_-][A-Za-z0-9._-]{0,63}/(rotate|config)$
  acl operation url_reg ^/v1/transit/(encrypt|decrypt)/[A-Za-z0-9_-][A-Za-z0-9._-]{0,63}$
  http-request set-var(txn.route) str(health) if root_scope health { method GET }
  {{- if .Values.ui.enabled }}
  http-request set-var(txn.route) str(ui) if root_scope ui { method GET }
  {{- end }}
  http-request set-var(txn.route) str(evidence) if root_scope evidence_read { method GET }
  http-request set-var(txn.route) str(evidence) if root_scope evidence_lookup { method POST }
  http-request set-var(txn.route) str(recovery-control) if root_scope control_kv { method GET }
  http-request set-var(txn.route) str(recovery-control) if root_scope control_transit { method POST }
  http-request set-var(txn.route) str(recovery-login) if root_scope service_ids { method GET }
  http-request set-var(txn.route) str(recovery-login) if root_scope service_rotate { method POST }
  http-request set-var(txn.route) str(membership) if root_scope membership { method GET }
  http-request set-var(txn.route) str(step-down) if root_scope step_down { method POST }
  http-request set-var(txn.route) str(namespace) if root_scope namespaces { method GET POST DELETE }
  http-request set-var(txn.route) str(snapshot) if root_scope snapshot { method GET }
  http-request set-var(txn.route) str(restore) if root_scope snapshot { method POST }
  http-request set-var(txn.route) str(engine) if child_scope child_name engine { method GET POST }
  http-request set-var(txn.route) str(inventory) if child_scope child_name empty_inventory { method GET }
  http-request set-var(txn.route) str(inventory) if child_scope child_name nested_inventory { method GET }
  http-request set-var(txn.route) str(kv) if child_scope child_name kv { method GET POST }
  http-request set-var(txn.route) str(history) if child_scope child_name kv_history { method GET }
  http-request set-var(txn.route) str(metadata) if child_scope child_name kv_metadata { method GET }
  http-request set-var(txn.route) str(metadata-stamp) if child_scope child_name kv_metadata { method POST }
  http-request set-var(txn.route) str(metadata-forget) if child_scope child_name kv_metadata { method DELETE }
  http-request set-var(txn.route) str(destroy) if child_scope child_name kv_destroy { method POST }
  http-request set-var(txn.route) str(visibility) if child_scope child_name kv_visibility { method POST }
  http-request set-var(txn.route) str(key) if child_scope child_name key { method GET POST DELETE }
  http-request set-var(txn.route) str(key-action) if child_scope child_name key_action { method POST }
  http-request set-var(txn.route) str(transit) if child_scope child_name operation { method POST }
  http-request return status 404 if { var(txn.route) -m str refused }
  http-after-response set-header Cache-Control no-store
  default_backend active

backend active
  option httpchk
  http-request set-timeout server 30m if { var(txn.route) -m str snapshot restore }
  http-check send meth GET uri /v1/sys/health ver HTTP/1.1 hdr Host {{ $host }}
  http-check expect status 200
  {{- range $i := until (include "vault.memberCount" . | int) }}
  {{- $host := include "vault.memberHost" (dict "id" $.Values.installationID "index" $i "service" $service) }}
  server voter{{ if $i }}-{{ $i }}{{ end }} {{ $host }}.cluster.local:8200 resolvers cluster init-addr none resolve-prefer ipv4 ssl ca-file /tls/server-ca.crt verify required verifyhost {{ $host }} sni str({{ $host }}) check check-sni {{ $host }}
  {{- end }}
{{- end }}
