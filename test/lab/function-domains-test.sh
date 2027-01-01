#!/usr/bin/env bash
# Run the suspend checkpoint offline. Only the stream exit code varies.
set -euo pipefail
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
export API_A=https://a.test API_B=https://b.test PROJECT_A=a PROJECT_B=b
export FUNCTION_A=fn-0000000000000001 FUNCTION_B=fn-0000000000000002 PRIVATE_FUNCTION=fn-0000000000000003
export ZONE=fn.test NATIVE=a.fn.test PRIVATE_HOST=private.test HOST=a.tenant.test OTHER_HOST=b.tenant.test
export VIP=192.0.2.1 POD_A=192.0.2.2:8443 POD_B=192.0.2.3:8443 MARKER=a OTHER_MARKER=b PRIVATE_MARKER=c
export AUTH_A=$tmp/a AUTH_B=$tmp/b TOKEN_A=$tmp/token TOKEN_B=$tmp/token
export API_CA=$AUTH_A PRIVATE_CA=$AUTH_A EDGE_CA=$AUTH_A ISSUER_CA=$AUTH_A
printf 'Authorization: Bearer fixture\n' | tee "$AUTH_A" >"$AUTH_B"
printf 'Proxcloud-Function-Token: %043d\n' 0 >"$TOKEN_A"

sleep() { [[ $1 == 6 ]]; }
curl() {
    case ${!#} in
        */stream) printf '%s\n' "$MARKER"; touch "$stream"; return "$stream_rc" ;;
        */domain)
            if [[ -f $stream ]]; then
                printf '{"data":{"hostname":"%s","status":"BLOCKED","reasonCode":"NOT_ELIGIBLE"}}200' "$HOST"
            else
                printf '{"data":{"hostname":"%s","status":"ACTIVE"}}200' "$HOST"
            fi ;;
        */functions/"$FUNCTION_A") printf '{"data":{"suspended":true,"instances":0}}200' ;;
        "https://$NATIVE/") printf 404 ;;
        "https://$HOST/") return 35 ;;
        *) return 1 ;;
    esac
}
export -f curl sleep
for rc in 92 18 56 0 28; do
    export stream_rc=$rc stream=$tmp/$rc
    status=0
    out=$(bash "$(dirname "$0")/function-domains.sh" --disposable-lab suspend 2>&1) || status=$?
    if [[ $rc == 28 ]]; then
        [[ $status == 1 && $out == *'stream failed or outlived suspension' ]] || exit 1
    elif [[ $status != 0 || $out != *'Observed: suspend' ]]; then
        printf 'Unexpected failure for curl exit %s: %s\n' "$rc" "$out" >&2
        exit 1
    fi
done
