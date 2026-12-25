#!/usr/bin/env bash
# Put one Helm release on the job's PATH: the official archive of HELM_VERSION, checked by HELM_SIZE and HELM_SHA256
# before the binary is taken out of it (helm.yml, charts-mirror.yml). Another version changes the three together; the
# sha256 is in https://get.helm.sh/helm-v<version>-linux-amd64.tar.gz.sha256sum and in the notes of Helm's release.
set -euo pipefail
dir="$RUNNER_TEMP/helm"
mkdir -p "$dir"
curl --fail --silent --show-error --location --retry 3 \
  --proto '=https' --proto-redir '=https' \
  "https://get.helm.sh/helm-v${HELM_VERSION}-linux-amd64.tar.gz" \
  --output "$dir/helm.tar.gz"
test "$(stat -c %s "$dir/helm.tar.gz")" = "$HELM_SIZE"
printf '%s  %s\n' "$HELM_SHA256" "$dir/helm.tar.gz" | sha256sum --check --strict
tar xzf "$dir/helm.tar.gz" -C "$dir" --strip-components=1 linux-amd64/helm
printf '%s\n' "$dir" >> "$GITHUB_PATH"
