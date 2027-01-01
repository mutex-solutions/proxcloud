#!/bin/sh
# Stage 50, on both clusters: `clusterctl init` for the providers of the arguments that the cluster does not have.
#   capi-init.sh --core cluster-api:v1.14.4 --infrastructure proxmox:v0.9.2 ...   (the flags of clusterctl init)
# clusterctl writes a provider into its inventory after every object of it, so one whose install was cut off is not listed
# and is installed again. A provider that is listed stays at the version it has. Listed does not mean running, and this does
# not wait: the callers first repair what upstream's manifests get wrong (image, memory), then check each controller.
set -eu

inventory=providers.clusterctl.cluster.x-k8s.io
# No inventory is an empty cluster; any other failure of kubectl stops here.
crd=$(kubectl get crd "$inventory" --ignore-not-found -o name)
have=""
[ -z "$crd" ] || have=$(kubectl get "$inventory" -A -o jsonpath='{range .items[*]}{.type} {.providerName}{"\n"}{end}')

missing=""
while [ "$#" -gt 0 ]; do
  case "$1" in
    --core) type=CoreProvider ;;
    --bootstrap) type=BootstrapProvider ;;
    --control-plane) type=ControlPlaneProvider ;;
    --infrastructure) type=InfrastructureProvider ;;
    --ipam) type=IPAMProvider ;;
    --addon) type=AddonProvider ;;
    *) echo "capi-init.sh: unknown flag $1" >&2; exit 2 ;;
  esac
  printf '%s\n' "$have" | grep -Fxq "$type ${2%%:*}" || missing="$missing $1 $2"
  shift 2
done
[ -n "$missing" ] || exit 0

echo "installing:$missing"
# Empty on purpose: a manager-level credential silently wins over every ProxmoxCluster.credentialsRef,
# which is what makes CAPMOX answer "not authorized to access endpoint" with the wrong token.
export PROXMOX_URL="" PROXMOX_TOKEN="" PROXMOX_SECRET=""
# $missing holds only the flags and NAME:VERSION words of versions.yml, so splitting it is safe.
# shellcheck disable=SC2086
exec clusterctl init $missing
