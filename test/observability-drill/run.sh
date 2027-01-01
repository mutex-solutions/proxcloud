#!/usr/bin/env bash
# The monitoring drill (README.md): runs drill.py and removes its containers and its folder at the end, also after a
# failure or Ctrl-C. Needs Docker and python3, on a machine that reaches both API replicas.
#   bash test/observability-drill/run.sh [--list] [--only POINT[,POINT...]]
set -euo pipefail
umask 077

here="$(cd "$(dirname "$0")" && pwd)"
DRILL_WORK="$(mktemp -d "${TMPDIR:-/tmp}/observability-drill.XXXXXX")"
DRILL_NAME="proxcloud-${DRILL_WORK##*/}"
export DRILL_WORK DRILL_NAME

# Removes the containers that drill.py has started: Docker wrote their IDs into the folder. --list starts none.
finish() {
  local status=$? file id
  for file in "$DRILL_WORK"/*.cid; do
    [ -e "$file" ] || continue
    id="$(cat "$file")"
    if [ -z "$id" ] || ! docker rm -f "$id" >/dev/null 2>&1; then
      echo "LEFT  do it by hand: remove the container $DRILL_NAME-$(basename "$file" .cid), if there is one"
      status=1
    fi
  done
  rm -rf "$DRILL_WORK"
  exit "$status"
}
trap finish EXIT

# In the background, so that a signal reaches the shell at once; drill.py then takes back what it changed.
python3 -I "$here/drill.py" "$@" &
child=$!
trap 'kill -TERM "$child" 2>/dev/null || true' INT TERM HUP
while :; do
  status=0
  wait "$child" || status=$?
  kill -0 "$child" 2>/dev/null || break
done
exit "$status"
