#!/usr/bin/env bash
# Observable checkpoints only. See function-domains.md for fixtures and operator actions.
set +x
set -euo pipefail
usage() {
    printf '%s\n' 'Usage: function-domains.sh --disposable-lab STEP (see function-domains.md)' \
        'old off directory race missing wrong active cold-vip cold-a cold-b rate billing renew timeout lost suspend expire remove rebind control' >&2
    exit 2
}
[[ $# == 2 && $1 == --disposable-lab ]] || usage
step=$2
die() { printf 'Stopped: %s\n' "$1" >&2; exit 1; }
for key in API_A API_B PROJECT_A PROJECT_B FUNCTION_A FUNCTION_B PRIVATE_FUNCTION ZONE NATIVE PRIVATE_HOST HOST OTHER_HOST \
    VIP POD_A POD_B MARKER PRIVATE_MARKER OTHER_MARKER AUTH_A AUTH_B API_CA PRIVATE_CA EDGE_CA ISSUER_CA; do
    [[ -n ${!key:-} ]] || usage
done
for api in "$API_A" "$API_B"; do [[ $api =~ ^https://[A-Za-z0-9.-]+(:[0-9]+)?$ ]] || usage; done
for id in "$PROJECT_A" "$PROJECT_B"; do [[ $id =~ ^[A-Za-z0-9_-]+$ ]] || usage; done
for id in "$FUNCTION_A" "$FUNCTION_B" "$PRIVATE_FUNCTION"; do [[ $id =~ ^fn-[a-f0-9]{16}$ ]] || usage; done
for host in "$ZONE" "$NATIVE" "$PRIVATE_HOST" "$HOST" "$OTHER_HOST"; do [[ $host =~ ^[a-z0-9-]+(\.[a-z0-9-]+)+$ ]] || usage; done
for file in "$API_CA" "$PRIVATE_CA" "$EDGE_CA" "$ISSUER_CA" "$AUTH_A" "$AUTH_B"; do [[ -f $file && -s $file && -r $file ]] || usage; done
for file in "$AUTH_A" "$AUTH_B"; do [[ $(<"$file") =~ ^Authorization:\ Bearer\ [^[:space:]]+$ ]] || usage; done
if [[ $step != old && $step != off && $step != directory ]]; then
    for file in "${TOKEN_A:-}" "${TOKEN_B:-}"; do
        [[ -f $file && -r $file && $(<"$file") =~ ^Proxcloud-Function-Token:\ [a-zA-Z0-9_-]{43}$ ]] || usage
    done
fi
ip='([0-9]{1,3}\.){3}[0-9]{1,3}'
[[ $VIP =~ ^$ip$ && $POD_A =~ ^$ip:[0-9]+$ && $POD_B =~ ^$ip:[0-9]+$ && $POD_A != "$POD_B" &&
   $POD_A != "$VIP:443" && $POD_B != "$VIP:443" && $API_A != "$API_B" && $AUTH_A != "$AUTH_B" &&
   $PROJECT_A != "$PROJECT_B" && $FUNCTION_A != "$FUNCTION_B" && $FUNCTION_A != "$PRIVATE_FUNCTION" && $HOST != "$OTHER_HOST" &&
   $NATIVE == "${NATIVE%%.*}.$ZONE" && $MARKER != "$OTHER_MARKER" && $MARKER != "$PRIVATE_MARKER" ]] || usage
endpoints=("$VIP:443" "$POD_A" "$POD_B")
a="$PROJECT_A/functions/$FUNCTION_A" b="$PROJECT_B/functions/$FUNCTION_B"
post=(--json "{\"hostname\":\"$HOST\"}")
http=(curl -q -s --proto '=https' --noproxy '*' --connect-timeout 5 --max-time 60)
request() {
    local want=$1; shift
    body=$("${http[@]}" --max-filesize 1048576 -w '%{http_code}' "$@") || die 'connection or TLS failure'
    code=${body: -3}; body=${body%???}
    [[ " $want " == *" $code "* ]] || die "HTTP $code, expected $want"
}
api() { request "$1" --cacert "$API_CA" -H "@$3" -X "$4" "$2/api/v1/project/$5" "${@:6}"; }
check() { jq -e "$@" >/dev/null 2>&1 <<<"$body" || die 'unexpected fixture or response'; }
state() {
    local until=$((SECONDS+300))
    while :; do
        api 200 "${2:-$API_A}" "${3:-$AUTH_A}" GET "${4:-$a}/domain"
        check --arg host "$HOST" '.data.hostname == $host'
        if jq -e --arg previous "${last:-}" ".data | $1" >/dev/null 2>&1 <<<"$body"; then return; fi
        (( SECONDS < until )) || die 'domain state timed out'; sleep 5
    done
}
target() {
    local name
    name=$(jq -er --arg host "$HOST" '.data.trafficRecord | select(.type=="CNAME" and .name==$host) | .target' <<<"$body" 2>/dev/null) || die 'missing CNAME'
    [[ ${name%%.*} =~ ^xfd-[a-f0-9]{32}$ && $name == "${name%%.*}.$ZONE" ]] || die 'invalid CNAME target'
    printf '%s\n' "$name"
}
lookup() {
    local answer
    answer=$(dig +time=3 +tries=1 +noall +comments +answer "$HOST." CNAME) || die 'DNS failed'
    [[ $answer =~ status:\ (NOERROR|NXDOMAIN), ]] || die 'inconclusive DNS'
    cname=$(awk '$4=="CNAME" {print tolower($5)}' <<<"$answer")
}
invoke() { request 200 --cacert "$ISSUER_CA" --connect-to "$HOST:443:$1" -H "@$TOKEN_A" "https://$HOST/"; [[ $body == "$MARKER" ]] || die 'wrong alias response'; }
native() { request "$1" --cacert "$EDGE_CA" --connect-to "$NATIVE:443:$2" -H "@$TOKEN_A" "https://$NATIVE/"; [[ $1 != 200 || $body == "$MARKER" ]] || die 'wrong native response'; }
withdrawn() {
    sleep 6 # Let both proxies poll after the status change.
    for endpoint in "${endpoints[@]}"; do
        native "$1" "$endpoint"
        local rc=0
        "${http[@]}" --cacert "$ISSUER_CA" --connect-to "$HOST:443:$endpoint" -o /dev/null "https://$HOST/" || rc=$?
        [[ $rc == 35 ]] || die 'expected a rejected TLS handshake on a reachable edge'
    done
}
serial() {
    timeout 10 openssl s_client -connect "$1" -servername "$HOST" -verify_hostname "$HOST" -verify_return_error -CAfile "$ISSUER_CA" </dev/null 2>/dev/null |
        openssl x509 -noout -serial 2>/dev/null || die 'cannot verify leaf serial'
}
private_control() {
    api 200 "$API_A" "$AUTH_A" GET "$PROJECT_A/functions/$PRIVATE_FUNCTION"
    check --arg host "$PRIVATE_HOST" '.data.host==$host and .data.exposure=="private"'
    request 200 --cacert "$PRIVATE_CA" "https://$PRIVATE_HOST/"; [[ $body == "$PRIVATE_MARKER" ]] || die 'private control failed'
}
case $step in
directory)
    [[ ${PROXCLOUD_CERTIFICATES_TEST_DIRECTORY:-} == https://* && -s ${PROXCLOUD_CERTIFICATES_TEST_CA_FILE:-} ]] || usage
    request 200 --cacert "$PROXCLOUD_CERTIFICATES_TEST_CA_FILE" "$PROXCLOUD_CERTIFICATES_TEST_DIRECTORY"
    check '.newNonce and .newAccount and .newOrder' ;;
old|off)
    private_control
    for origin in "$API_A" "$API_B"; do
        api 200 "$origin" "$AUTH_A" GET "$a"
        api 404 "$origin" "$AUTH_A" GET "$a/domain"
        want=403; if [[ $step == old ]]; then want=404; fi
        api "$want" "$origin" "$AUTH_A" POST "$a/domain" "${post[@]}"
    done ;;
race)
    api 200 "$API_A" "$AUTH_A" GET "$a"; check --arg label "${NATIVE%%.*}" '(.data.host|split(".")[0])==$label and .data.exposure=="public"'
    api 200 "$API_B" "$AUTH_B" GET "$b"; check '.data.exposure=="public"'
    api 404 "$API_A" "$AUTH_A" GET "$a/domain"; api 404 "$API_B" "$AUTH_B" GET "$b/domain"
    api 202 "$API_A" "$AUTH_A" POST "$a/domain" "${post[@]}" & first=$!
    api 202 "$API_B" "$AUTH_B" POST "$b/domain" "${post[@]}" & second=$!
    wait "$first"; wait "$second"
    state '.status=="PENDING_DNS"'; first=$(target)
    state '.status=="PENDING_DNS"' "$API_B" "$AUTH_B" "$b"; second=$(target)
    [[ $first != "$second" ]] || die 'shared proof target'
    for method in GET POST DELETE; do
        args=(); if [[ $method == POST ]]; then args=("${post[@]}"); fi
        api 404 "$API_B" "$AUTH_B" "$method" "$PROJECT_B/functions/$FUNCTION_A/domain" "${args[@]}"
        api '403 404' "$API_B" "$AUTH_B" "$method" "$a/domain" "${args[@]}"
    done
    printf 'A: %s\nB: %s\n' "$first" "$second" ;;
missing|wrong)
    lookup; api 200 "$API_A" "$AUTH_A" GET "$a/domain"; current=$(target)
    [[ $step == missing && -z $cname || $step == wrong && -n $cname && $cname != "$current." ]] || die 'wrong DNS fixture'
    last=$(jq -r '.data.checkedAt // ""' <<<"$body" 2>/dev/null)
    state '.status=="PENDING_DNS" and .reasonCode=="DNS_MISSING" and .checkedAt!=null and .checkedAt!=$previous'
    withdrawn 200 ;;
active|cold-vip|cold-a|cold-b|timeout)
    if [[ $step == timeout ]]; then state '.status=="ACTIVE" and .reasonCode=="DNS_UNAVAILABLE"'; else
        state '.status=="ACTIVE" and .reasonCode!="DNS_UNAVAILABLE"'; lookup; current=$(target); [[ $cname == "$current." ]] || die 'wrong CNAME'
    fi
    sleep 6 # ACTIVE records publication, not a proxy poll.
    if [[ $step == active ]]; then
        private_control
        request 200 --cacert "$ISSUER_CA" -H "@$TOKEN_A" "https://$HOST/"; [[ $body == "$MARKER" ]] || die 'wrong public response'
    fi
    if [[ $step == cold-* ]]; then
        api 200 "$API_A" "$AUTH_A" GET "$a"; check '.data.status=="IDLE" and .data.instances==0'
        case $step in cold-a) invoke "$POD_A";; cold-b) invoke "$POD_B";; cold-vip) invoke "$VIP:443";; esac
    fi
    for endpoint in "${endpoints[@]}"; do
        invoke "$endpoint"; native 200 "$endpoint"
        request 401 --cacert "$ISSUER_CA" --connect-to "$HOST:443:$endpoint" "https://$HOST/"
        private=${PRIVATE_HOST%%.*}.$ZONE
        request 404 --cacert "$EDGE_CA" --connect-to "$private:443:$endpoint" "https://$private/"
    done ;;
rate) invoke "$POD_A"; native 429 "$POD_A" ;;
billing)
    api 200 "$API_A" "$AUTH_A" POST "$PROJECT_A/resource?type=FUNCTION"
    check --arg id "$FUNCTION_A" '[.data[]|select(.externalId==$id)] | length==1 and (.[0].data|.status=="RUNNING" and .billedInstances==1 and .readyAt!=null)' ;;
renew)
    before=$(serial "$POD_A"); other=$(serial "$POD_B"); [[ $before == "$other" ]] || die 'initial serials differ'
    end=$((SECONDS+2100))
    while :; do
        one=$(serial "$POD_A"); two=$(serial "$POD_B")
        for endpoint in "${endpoints[@]}"; do invoke "$endpoint"; done
        [[ $one != "$before" && $one == "$two" ]] && break
        (( SECONDS < end )) || die 'renewal timed out'; sleep 5
    done ;;
lost)
    state '.status=="BLOCKED" and .reasonCode=="DNS_LOST"'; withdrawn 200
    state '.status=="BLOCKED" and .reasonCode=="IN_USE"' "$API_B" "$AUTH_B" "$b" ;;
suspend)
    state '.status=="ACTIVE"'
    rc=0
    "${http[@]}" -fN --max-time 180 --cacert "$ISSUER_CA" -H "@$TOKEN_A" --connect-to "$HOST:443:$POD_A" "https://$HOST/stream" |
        { read -r line && [[ $line == "$MARKER" ]] || exit 1; printf 'Suspend A now.\n'; while read -r line; do [[ $line == "$MARKER" ]] || exit 1; done; } || rc=$?
    # A revoked stream can end with a partial response or connection loss on HTTP/1, or a stream reset on HTTP/2.
    [[ $rc == 0 || $rc == 18 || $rc == 56 || $rc == 92 ]] || die 'stream failed or outlived suspension'
    api 200 "$API_A" "$AUTH_A" GET "$a"; check '.data.suspended and .data.instances==0'
    state '.status=="BLOCKED" and .reasonCode=="NOT_ELIGIBLE"'; withdrawn 404 ;;
expire)
    for endpoint in "${endpoints[@]}"; do invoke "$endpoint"; done
    printf 'Stop both publishers within 30 seconds. Keep the native function warm.\n'; sleep 945; withdrawn 200 ;;
remove)
    state '.status=="ACTIVE"'; previous=$(target); lookup; [[ $cname == "$previous." ]] || die 'wrong CNAME'
    started=$SECONDS; api 202 "$API_A" "$AUTH_A" DELETE "$a/domain"
    state '.status=="REMOVING"' "$API_B" "$AUTH_A"
    while :; do
        sleep 10; api '200 404' "$API_B" "$AUTH_A" GET "$a/domain"; [[ $code == 404 ]] && break
        check '.data.status=="REMOVING"'; (( SECONDS-started < 1200 )) || die 'retirement timed out'
    done
    (( SECONDS-started >= 910 )) || die 'binding retired before the expiry fence'
    api 404 "$API_A" "$AUTH_A" GET "$a/domain"; withdrawn 200; printf 'Old target: %s\n' "$previous" ;;
rebind)
    lookup; [[ ${OLD_TARGET:-} == xfd-*."$ZONE" && $cname == "$OLD_TARGET." ]] || die 'leave the stale CNAME in place'
    api 404 "$API_A" "$AUTH_A" GET "$a/domain"; api 202 "$API_A" "$AUTH_A" POST "$a/domain" "${post[@]}"
    state '.status=="PENDING_DNS" and .checkedAt!=null'; fresh=$(target); [[ $cname != "$fresh." ]] || die 'target reused'
    withdrawn 200; printf 'New target: %s\n' "$fresh" ;;
control)
    api 200 "$API_B" "$AUTH_B" GET "$b/domain"; check --arg h "$OTHER_HOST" '.data.hostname==$h and .data.status=="ACTIVE"'
    request 200 --cacert "$ISSUER_CA" -H "@$TOKEN_B" "https://$OTHER_HOST/"; [[ $body == "$OTHER_MARKER" ]] || die 'other project control failed' ;;
*) usage ;;
esac
printf 'Observed: %s\n' "$step"
