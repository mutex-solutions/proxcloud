type Exchange = { audience: string; tokenUrl: string }

// JSON strings are also YAML double-quoted scalars. Shell arguments need their own quoting.
const shellQuote = (s: string) => `'${s.replaceAll("'", "'\\''")}'`

function exchange({ audience, tokenUrl }: Exchange) {
  return [
    `response=$(printf '%s' "$subject_token" | curl --fail --silent --show-error --globoff \\`,
    `  --data-urlencode 'grant_type=urn:ietf:params:oauth:grant-type:token-exchange' \\`,
    `  --data-urlencode 'subject_token_type=urn:ietf:params:oauth:token-type:jwt' \\`,
    `  --data-urlencode 'subject_token@-' \\`,
    `  --data-urlencode ${shellQuote(`audience=${audience}`)} \\`,
    `  --url ${shellQuote(tokenUrl)})`,
  ]
}

export function podSnippet(rule: Exchange & { namespace: string; account: string }) {
  return `apiVersion: v1
kind: Pod
metadata:
  name: proxcloud-workload
  namespace: ${JSON.stringify(rule.namespace)}
spec:
  serviceAccountName: ${JSON.stringify(rule.account)}
  automountServiceAccountToken: false
  restartPolicy: Never
  containers:
    - name: workload
      image: python:3.14-bookworm
      command: ["/bin/sh", "-ec"]
      args:
        - |
          subject_token=$(cat /var/run/proxcloud/token)
${exchange(rule).map((line) => `          ${line}`).join("\n")}
          access_token=$(printf '%s' "$response" | python3 -c 'import json, sys; print(json.load(sys.stdin)["access_token"])')
          # Use "$access_token" as a bearer token here. Do not print it.
          printf '%s\\n' 'ProxCloud token exchange succeeded.'
      volumeMounts:
        - name: proxcloud-identity
          mountPath: /var/run/proxcloud
          readOnly: true
  volumes:
    - name: proxcloud-identity
      projected:
        sources:
          - serviceAccountToken:
              audience: ${JSON.stringify(rule.audience)}
              expirationSeconds: 600
              path: token
`
}

export function githubSnippet(rule: Exchange & { branch: string }) {
  // GitHub uses glob patterns here; match this branch literally.
  const branch = rule.branch.replace(/[\\*?+![\]]/g, "\\$&")
  const request = shellQuote(`&audience=${encodeURIComponent(rule.audience)}`)
  return `name: ProxCloud workload
on:
  push:
    branches: [${JSON.stringify(branch)}]
jobs:
  exchange:
    runs-on: ubuntu-latest
    permissions:
      id-token: write
    steps:
      - name: Exchange GitHub identity for a ProxCloud token
        shell: bash
        run: |
          set +x
          subject_token=$(printf 'Authorization: Bearer %s\\n' "$ACTIONS_ID_TOKEN_REQUEST_TOKEN" |
            curl --fail --silent --show-error --globoff --header @- \\
              --url "$ACTIONS_ID_TOKEN_REQUEST_URL"${request} | jq -er '.value')
${exchange(rule).map((line) => `          ${line}`).join("\n")}
          access_token=$(printf '%s' "$response" | jq -er '.access_token')
          printf '::add-mask::%s\\n' "$access_token"
          # Use "$access_token" as a bearer token in this step. Do not print it.
`
}
