#!/usr/bin/env bash
# Run on the release runner after qualifying both images. See docs/ci-release.md.
set -euo pipefail

declare -Ar pins=(
  [builder]=0.3.745@sha256:80a4779e8c236065f00b23ed76795b28c8709766d0c65a6167e10817af88fe33
  [run]=0.1.282@sha256:377c0a5b802ff406fd6b0fafd7171199dbca85717d93ec6fc2a55fb92596e56d
)
mirror=ghcr.io/mutex-solutions/proxcloud-buildpacks

case "$*" in
  copy) auth=(--mount "type=bind,src=${DOCKER_CONFIG:?}/config.json,dst=/docker/config.json,readonly" -e DOCKER_CONFIG=/docker) ;;
  verify) auth=() ;;
  *) printf 'Usage: %s copy|verify\n' "$0" >&2; exit 2 ;;
esac

crane() {
  docker run --rm --user "$(id -u):$(id -g)" "${auth[@]}" \
    gcr.io/go-containerregistry/crane:v0.22.1@sha256:1f968817b95790bed063f71175aa6b8ff879fa17064020415f3e18bb6e6a36e1 "$@"
}

check_image() {
  local repo=$1 pin=$2 got
  shift 2
  got=$(crane digest "$@" "$repo:${pin%@*}")
  if [[ $got != "${pin#*@}" ]]; then
    printf 'Manifest mismatch for %s:%s\n' "$repo" "${pin%@*}" >&2
    exit 1
  fi
  crane config "$repo@$got" | jq -e '.os == "linux" and .architecture == "amd64"' >/dev/null
}

# The upstream tag may name an index. The mirror tag must name the exact child manifest.
for kind in builder run; do
  check_image "docker.io/paketobuildpacks/$kind-jammy-full" "${pins[$kind]}" --platform=linux/amd64
done
for kind in builder run; do
  pin=${pins[$kind]}
  target=$mirror-$kind:${pin%@*}
  if [[ $1 == copy ]] && ! crane digest "$target" >/dev/null 2>&1; then
    crane copy --no-clobber --jobs=4 "docker.io/paketobuildpacks/$kind-jammy-full@${pin#*@}" "$target"
  fi
  check_image "$mirror-$kind" "$pin"
done

if [[ $1 == verify ]]; then
  printf '  buildpacksBuilder: "%s-builder:%s"\n  buildpacksRun: "%s-run:%s"\n' "$mirror" "${pins[builder]}" "$mirror" "${pins[run]}"
fi
