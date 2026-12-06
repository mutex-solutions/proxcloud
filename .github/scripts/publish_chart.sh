#!/usr/bin/env bash
# Push a packaged chart unless its version is published already (helm.yml, every publish job). A published version
# is never replaced (GHCR moves a tag on push, it does not refuse): the same content is skipped (a job run again),
# other content fails the job. The contents are compared file by file, the archives are not: helm package writes the
# time of packaging into them. A version is taken as absent only on Helm's "not found" for exactly this chart and
# version, or on GHCR's "denied" (its answer for a package that does not exist yet); any other failed read (a
# timeout, a 5xx) fails the job, so that a misread never pushes over a published version.
# Usage: publish_chart.sh <oci repository> <package .tgz>
set -euo pipefail
repo="$1" package="$2"
name="$(helm show chart "$package" | awk '/^name:/ {print $2}')"
version="$(helm show chart "$package" | awk '/^version:/ {print $2}')"
if ! answer="$(helm show chart "$repo/$name" --version "$version" 2>&1)"; then
  case "$(printf '%s\n' "$answer" | tail -n 1)" in
    "Error: failed to perform \"FetchReference\" on source: ${repo#oci://}/$name:$version: not found" | *denied*)
      helm push "$package" "$repo"
      exit 0 ;;
  esac
  echo "::error::cannot tell whether chart $name $version is published, so it is not pushed: $answer" >&2
  exit 1
fi
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
mkdir "$work/built" "$work/published"
tar -xzf "$package" -C "$work/built"
helm pull "$repo/$name" --version "$version" --untar --untardir "$work/published"
if diff -r "$work/published" "$work/built"; then
  echo "chart $name $version is already published with the same content: nothing to do."
  exit 0
fi
echo "::error::chart $name $version is already published with other content (diff above: published, then this" \
  "commit's). A published version is never replaced: release the change under a new chart version." >&2
exit 1
