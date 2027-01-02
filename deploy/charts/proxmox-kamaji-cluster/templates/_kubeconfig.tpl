{{- /*
client-go reloads a cert/key file pair, not the credentials embedded in admin.svc or value.
As in the services gateway, watch the mounted Secret and signal only its readers in this pod.
The native sidecar records the initial certificate before any reader starts. Its digest survives
an independent restart of the watcher, not a new pod. kubectl config view is local only.
*/ -}}
{{- define "pkc.kubeconfigReload" -}}
shareProcessNamespace: true
initContainers:
  - name: kubeconfig-reload
    image: {{ .image | quote }}
    restartPolicy: Always
    command: [/bin/sh, -ec]
    args:
      - |
        file=/etc/{{ .volume }}/kubeconfig
        last=/run/reload/cert
        check() {
          content=$(sha256sum "$file" 2>/dev/null) || return 0
          [ "$content" != "$previous" ] || return 0
          cert=$(kubectl config view --kubeconfig="$file" --minify --raw -o jsonpath='{.users[0].user.client-certificate-data}' 2>/dev/null) || return 0
          [ -n "$cert" ] || return 0
          now=$(printf %s "$cert" | sha256sum)
          if [ -s "$last" ] && [ "$now" != "$(cat "$last")" ]; then
            for p in /proc/[0-9]*; do
              tr '\n\000' ' \n' 2>/dev/null <"$p/cmdline" | grep -Fxq -e "--kubeconfig=$file" || continue
              kill -TERM "${p##*/}" 2>/dev/null || true
            done
          fi
          printf '%s\n' "$now" >"$last.tmp"
          mv "$last.tmp" "$last"
          previous=$content
        }
        while :; do check; sleep 30; done
    startupProbe: {exec: {command: [/bin/sh, -c, "test -s /run/reload/cert"]}, periodSeconds: 1, failureThreshold: 60}
    securityContext: {allowPrivilegeEscalation: false, readOnlyRootFilesystem: true, capabilities: {drop: [ALL]}, seccompProfile: {type: RuntimeDefault}}
    resources: {requests: {cpu: 5m, memory: 16Mi}, limits: {memory: 128Mi}}
    volumeMounts:
      - {name: {{ .volume }}, mountPath: /etc/{{ .volume }}, readOnly: true}
      - {name: reload, mountPath: /run/reload}
{{- end -}}
