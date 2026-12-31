#!/usr/bin/env bash
# Download the sealed archive and keep the portal's receipt outside it.
set -euo pipefail
umask 077
: "${OPERATOR_TOKEN:?set OPERATOR_TOKEN to an interactive operator token}"
if [[ $# != 2 || ! $1 =~ ^https://[^?#]+/api/v1/admin/platform/installations/pi-[0-9a-f]{8}/vault$ ]]; then
  echo 'usage: vault-export.sh HTTPS_VAULT_URL NEW_DIRECTORY' >&2
  exit 2
fi

get() {
  printf 'Authorization: Bearer %s\n' "$OPERATOR_TOKEN" |
    curl -qfsS --proto '=https' --header @- --url "$1"
}

# Refuse an existing directory, including an earlier good export.
mkdir -- "$2"
cd -- "$2"
trap 'rm -f -- export.tar receipt.json; rmdir -- "$PWD"' EXIT
get "$1/export" > export.tar
get "$1" | jq -ce '.data.lastExport | select(.sha256 and .bytes and .snapshotVersion and .journal)' > receipt.json
if [[ $(wc -c < export.tar) != "$(jq -r .bytes receipt.json)" ||
      $(sha256sum export.tar) != "$(jq -r .sha256 receipt.json)  export.tar" ]]; then
  echo 'Vault export does not match the portal receipt; download again.' >&2
  exit 1
fi
trap - EXIT
printf 'Verified %s/export.tar (SHA-256 %s)\n' "$2" "$(jq -r .sha256 receipt.json)"
