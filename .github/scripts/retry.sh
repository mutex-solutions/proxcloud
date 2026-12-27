#!/usr/bin/env bash
# retry.sh COMMAND [ARGUMENT...]: runs a download, up to three times, ten seconds apart, each try five minutes at most.
# For a tool that has no second try of its own (go, docker pull, helm, packer init, Trivy's database). Only for what is
# fetched before the tests: never for a test, whose failure is a finding (docs/ci-release.md, "Downloads").
set -uo pipefail
command -v timeout >/dev/null || timeout() { shift 2; "$@"; } # macOS has none
n=1
until timeout --kill-after=10 300 "$@"; do
  status=$?
  echo "download: try $n of 3 of [$*] failed with $status" >&2
  [ "$n" -lt 3 ] || { echo "::error title=Download failed::[$*] did not answer in 3 tries, and nothing after it has run"; exit "$status"; }
  n=$((n+1)); sleep 10
done
