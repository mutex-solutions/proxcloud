//go:build integration && guest

package integration

import (
	"crypto/elliptic"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	appfiles "github.com/mutex-solutions/proxcloud/apps"
	"github.com/mutex-solutions/proxcloud/internal/apps"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve/lbcerttest"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve/lbguesttest"
)

// Run Headscale, Caddy and the kernel router on an isolated bridge. A Debian
// guest owns the host routes. The IdP and dashboard are stand-ins.
func headscaleGuest(t *testing.T, bundle *apps.Bundle) {
	g := lbguesttest.New(t)
	const dir = "/opt/proxcloud-app/current/server/"
	const state = "/var/lib/proxcloud-vpn"
	const host = "vpn.example.org"
	tmp, err := os.MkdirTemp("/dev/shm", "headscale-guest-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(tmp) })
	relocate := strings.NewReplacer("/etc/proxcloud-app", g.Path("/etc/proxcloud-app"),
		"/etc/apt", g.Path("/etc/apt"), "/etc/docker", g.Path("/etc/docker"),
		"/etc/systemd", g.Path("/etc/systemd"), state, g.Path(state), "/run/proxcloud-app/enroll", tmp,
		"/run/proxcloud-app", g.Path("/run/proxcloud-app"))
	for _, name := range []string{"apply", "health", "router", "connect.html", "compose.yaml", "vpn-maintain", "Caddyfile", "headplane-key.service", "headplane-key.timer"} {
		data, err := appfiles.FS.ReadFile("vpn-headscale/server/" + name)
		if err != nil {
			t.Fatal(err)
		}
		g.Write(dir+name, relocate.Replace(string(data)))
	}
	g.Write("/etc/apt/apt.conf.d/empty", "")
	g.Write("/run/proxcloud-app/vpn-maintenance.lock", "")
	g.Stub("dpkg-docker.io", "not installed")
	g.Stub("dpkg-interrupted", "")
	g.Stub("dpkg-unmet", "")
	g.Write("bin/ip", `#!/bin/sh
exec /usr/bin/docker exec "$GUEST" ip "$@"`)
	g.Write("bin/systemctl", `#!/bin/sh
echo "$*" >> "$HOME/stub/systemctl-calls"
case "$*" in *systemd-networkd*) exec /usr/bin/docker exec "$GUEST" systemctl "$@" ;; esac`)
	// Like the load balancer fixture, supply the udev readiness record for
	// networkd's managed link. Neither dummy NIC can send traffic off-host.
	g.Write("network", `set -eu
for i in $(seq 1 50); do
    case $(systemctl is-system-running) in running|degraded) break ;; esac
    sleep .2
done
ip link add ens18 type dummy
ip link add ens19 type dummy
ip link set ens19 up
ip addr add 203.0.113.3/24 dev ens19
ip route add default via 203.0.113.1
mkdir -p /run/udev/data /run/systemd/network
echo I:1 > /run/udev/data/n$(cat /sys/class/net/ens18/ifindex)
printf '[Match]\nName=ens18\n\n[Network]\nAddress=192.0.2.4/24\nLinkLocalAddressing=no\n' > /run/systemd/network/10-guest.network
systemctl start systemd-networkd
/lib/systemd/systemd-networkd-wait-online -i ens18 --timeout=10`)
	cert := lbcerttest.New(t, lbcerttest.EC(t, elliptic.P256()), time.Now().Add(time.Hour), host)
	renewed := lbcerttest.New(t, lbcerttest.EC(t, elliptic.P256()), time.Now().Add(2*time.Hour), host)
	g.Write("ca.pem", cert.Root+renewed.Root)
	stage := func(chain, key string) {
		g.Write("/etc/proxcloud-app/tls/fullchain.pem", chain)
		g.Write("/etc/proxcloud-app/tls/privkey.pem", key)
	}
	stage(cert.Chain, cert.Key)
	// No listener on the build machine or path to the Internet.
	image := appGuestImage(t)
	prefix := `set -eu
export HOME=$PWD COMPOSE_PROJECT_NAME=xvp8-` + strings.ToLower(filepath.Base(tmp)) + `
export SSL_CERT_FILE=$HOME/ca.pem GUEST=$COMPOSE_PROJECT_NAME-guest
cd ` + dir + `
export VPN_DIR=` + state + ` FORM_HOSTNAME=vpn.example.org ROLE_SERVER_PUBLIC_IP=203.0.113.3
`
	run := func(script string, ok bool) string {
		t.Helper()
		exit, out, stderr := g.Run("sh", prefix+script, "sh", image)
		if strings.Contains(out+stderr, "CANARY") || strings.Contains(out+stderr, "hskey-api-") {
			t.Fatal("raw guest output escaped")
		}
		if (exit == 0) != ok {
			if strings.HasPrefix(out, "Failed while ") {
				t.Log(strings.Split(out, "\n")[0])
			}
			t.Fatalf("guest step: exit %d, want success %t", exit, ok)
		}
		return out
	}
	g.Write("start-guest", `set -eu
mkdir -p "$HOME/etc/systemd/networkd.conf.d"
docker run --rm -d --network none --privileged --name "$GUEST" --tmpfs /run --tmpfs /run/lock \
    -v "$HOME/etc/systemd/networkd.conf.d:/etc/systemd/networkd.conf.d:ro" "$1" /sbin/init`)
	run(`sh "$HOME/start-guest" "$1"`, true)
	t.Cleanup(func() { run(`docker rm -f "$GUEST"`, true) })
	run(`docker exec -i "$GUEST" sh < "$HOME/network"`, true)
	run(`docker compose config --format json | jq '
  del(.services.dex,.services.headplane,.networks.default.ipam) |
  .networks.default.internal = true |
  .volumes = {caddy:{},headscale:{},router:{}} |
  .services |= with_entries(.key as $name | .value |= (
    del(.ports,.networks.default.ipv4_address) | .pull_policy = "never" |
    .volumes |= map(if .target | startswith("/"+"var/lib/") then {type:"volume",source:$name,target:.target} else . end))) |
  .services.router.volumes += [{type:"bind",source:(env.HOME+"/ca.pem"),target:("/"+"etc/ssl/certs/ca-certificates.crt"),read_only:true}]
' > isolated.json
[ -s isolated.json ]
for image in $(jq -r '.services[].image' isolated.json); do
    docker image inspect "$image" >/dev/null 2>&1 || docker pull -q "$image"
done`, true)
	prefix += "export COMPOSE_FILE=isolated.json\n"
	t.Cleanup(func() { run("docker compose down -v --timeout 2", true) })
	run(`for name in caddy headscale router; do
    docker volume create --label com.docker.compose.project="$COMPOSE_PROJECT_NAME" --label com.docker.compose.volume="$name" "${COMPOSE_PROJECT_NAME}_$name"
done`, true)
	// The test user owns the bind mounts. Give container root read access to
	// these fixtures only; each service must run with its shipped capabilities.
	g.Write("bin/docker", `#!/bin/sh
set -e
case "$*" in
  'compose exec -T caddy caddy reload '* )
    if [ -e "$HOME/skip-reload" ] && [ "${*##* }" != --force ]; then exit 0; fi ;;
esac
case "$*" in
  'compose run --rm --no-deps -T --entrypoint caddy '*' validate '*|'compose up -d --no-deps caddy'|'compose exec -T caddy caddy '*)
    setfacl -Rm u:0:rX "$VPN_DIR/config/caddy" "$VPN_DIR/config/headscale" "$VPN_DIR/config/router" "$VPN_DIR/connect.html" "$HOME/ca.pem" ;;
  'compose up -d --force-recreate dex'|'compose up -d --force-recreate headplane'|'compose up -d --no-deps --force-recreate headplane') exit 0 ;;
  'compose exec -T router tailscale up '*)
    case "$*" in *'--auth-key=file:/run/enroll/authkey '*) ;; *) exit 1 ;; esac
    echo up >> "$HOME/joins"
    if [ -e "$HOME/reject" ]; then echo CANARY >&2; exit 1; fi
    setfacl -Rm u:0:rX `+tmp+` ;;
  'compose exec -T router tailscale set '*) echo set >> "$HOME/joins" ;;
  *CANARY*|*hskey-api-*) touch "$HOME/secret-in-argv"; exit 1 ;;
esac
exec /usr/bin/docker "$@"`)
	g.Write("bin/curl", `#!/bin/bash
set -eu
case "$*" in *'/dex/.well-known/openid-configuration') exit 0 ;; esac
addr=$(docker inspect --format '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$(docker compose ps -q caddy)")
exec /usr/bin/curl --max-time 5 --cacert "$HOME/ca.pem" "${@/198.18.0.2/$addr}"`)
	g.Write("bin/openssl", `#!/bin/bash
set -eu
test ! -e "$HOME/bad-tls"
addr=$(docker inspect --format '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$(docker compose ps -q caddy)")
exec /usr/bin/openssl "${@/198.18.0.2/$addr}"`)
	for _, name := range []string{"docker", "curl", "openssl"} {
		if err := os.Chmod(g.Path("bin/"+name), 0755); err != nil {
			t.Fatal(err)
		}
	}
	g.Write(dir+"vpn-policy", `#!/bin/sh
echo "policy $1" >> "$HOME/calls"`)
	set := func(reason, networks string) {
		t.Helper()
		f := apps.Facts{Reason: reason, Values: map[string]any{"hostname": host, "adminEmail": "admin@example.org"},
			Roles: map[string]apps.RoleFacts{"server": {PrivateIP: "192.0.2.4", PrivateGateway: "192.0.2.1", PublicIP: "203.0.113.3"}}}
		if reason != "certificate" {
			f.Prepared = map[string]string{"FORM_NETWORKS": networks}
		}
		env, err := bundle.Manifest.Env("server", f)
		if err != nil {
			t.Fatal(err)
		}
		g.Write("/etc/proxcloud-app/env", env)
	}
	set("install", "192.0.2.0/24 198.51.100.0/24")
	run("sh apply", false) // missing helper
	g.Write(dir+"vpn-auth", `#!/usr/bin/python3
import http.client
import os
import shutil
import subprocess
import sys
from pathlib import Path

home = Path(os.environ['HOME'])
state = Path(os.environ['VPN_DIR'])
action = sys.argv[1]
print('CANARY', file=sys.stderr)
with (home / 'calls').open('a') as log:
    print('auth ' + action, file=log)
if action == 'config':
    shutil.copyfile(state / 'config/headscale/base.json', state / 'config/headscale/config.yaml')
    (state / 'config/dex/config.yaml').touch()
if action in ('owner', 'health') and (home / 'bad-owner').exists():
    sys.exit(1)
if action == 'owner':
    container = subprocess.check_output(['docker', 'compose', 'ps', '-q', 'headscale'], text=True).strip()
    ip = subprocess.check_output(['docker', 'inspect', '--format', '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}', container], text=True).strip()
    client = http.client.HTTPConnection(ip, 8080, timeout=3)
    key = (state / 'config/headplane/api-key').read_text().strip()
    client.request('GET', '/api/v1/node', headers={'Authorization': 'Bearer ' + key})
    sys.exit(0 if client.getresponse().status == 200 else 1)
`)
	t.Log("check the data version and first dashboard gate")
	const marker = state + "/headscale/.proxcloud-version"
	const foreign = state + "/headscale/db.sqlite"
	g.Write(foreign, "foreign data")
	run(`sh apply`, false)
	run(`test ! -e "$VPN_DIR/headscale/.proxcloud-version"`, true)
	g.Write(marker, "9.9.9\n")
	run(`sh apply`, false)
	run(`test "$(cat "$VPN_DIR/headscale/db.sqlite")" = 'foreign data'
	      test "$(cat "$VPN_DIR/headscale/.proxcloud-version")" = '9.9.9'
	      test ! -e "$HOME/stub/apt-calls"`, true)
	g.Remove(foreign)
	g.Remove(marker)
	g.Write("bad-owner", "")
	if got := run(`timeout 45 sh apply`, false); got != "Failed while checking the local dashboard owner.\n" {
		t.Fatalf("the fixture did not reach the owner gate: %q", got)
	}
	run(`test "$(curl --resolve "$FORM_HOSTNAME:443:198.18.0.2" -so /dev/null -w '%{http_code}' "https://$FORM_HOSTNAME/admin/machines")" = 404`, true)
	g.Remove("bad-owner")
	t.Log("enroll the router and change its routes")
	for _, reject := range []bool{true, false} {
		if reject {
			g.Write("reject", "")
		}
		run("timeout 45 sh apply", !reject)
		if _, err := os.Stat(filepath.Join(tmp, "authkey")); !os.IsNotExist(err) {
			t.Fatal("enrollment key survived")
		}
		g.Remove("reject")
	}
	run(`test ! -e "$HOME/stub/dpkg-interrupted" && test ! -e "$HOME/stub/dpkg-unmet"
grep -q 'docker.io docker-cli docker-compose .* unattended-upgrades' "$HOME/stub/apt-calls"
for folder in "$VPN_DIR" "$VPN_DIR/headscale" "$VPN_DIR/router"; do test "$(stat -c %a "$folder")" = 700; done
pinned=$(cat "$VPN_DIR/headscale/.proxcloud-version")
docker compose exec -T headscale /ko-app/headscale version | grep -Fq "$pinned"
grep -q -- '--accept-routes' "$VPN_DIR/connect.html"
if grep -Eq '192\.0\.2\.|198\.51\.100\.|authkey|CANARY' "$VPN_DIR/connect.html"; then exit 1; fi
sh health`, true)
	const filter = `docker compose exec -T router iptables-nft -S FORWARD`
	before := run(filter, true)
	if !strings.HasPrefix(before, "-P FORWARD DROP\n") || !strings.Contains(before, "-s 198.51.100.0/24 -d 100.64.0.0/10 -i eth0 -o tailscale0 -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT") {
		t.Fatal("expected an established return path only from selected networks")
	}
	const node = `docker compose exec -T headscale /ko-app/headscale nodes list -o json | jq -er 'select(length == 1) | .[0].node_key | select(length > 0)'`
	first := run(node, true)
	for _, bad := range []string{"bad-tls", "bad-owner"} {
		g.Write(bad, "")
		run("sh health", false)
		g.Remove(bad)
	}
	const direct = `docker compose exec -T router tailscale status --json --peers=false | jq -e '.Self.Addrs | index("203.0.113.3:41641") != null'`
	run(direct, true)
	// An unattended upgrade restarts networkd without restarting Docker.
	const routed = `ip route get 198.51.100.4 | grep -q 'via 192.0.2.1 dev ens18 src 192.0.2.4'`
	run(`docker exec "$GUEST" systemctl restart systemd-networkd
	docker exec "$GUEST" /lib/systemd/systemd-networkd-wait-online -i ens18 --timeout=10
	`+routed, true)
	run(`ip route del 198.51.100.0/24; python3 router routes; `+routed, true) // boot with only connected routes
	set("settings", "192.0.2.0/24")
	run("timeout 45 sh apply", true)
	run(`test "$(grep -c systemd-networkd "$HOME/stub/systemctl-calls")" = 1
	test -z "$(ip route show 198.51.100.0/24)"; sh health`, true)
	run(direct, true)
	after := run(filter, true)
	if strings.Contains(after, "198.51.100.0/24") || strings.Count(after, "-j ACCEPT") != 2 || !strings.Contains(after, "-d 192.0.2.0/24 -i tailscale0 -o eth0 -j ACCEPT") {
		t.Fatal("shrink did not remove both directions of the old flow")
	}
	if run(node, true) != first || run(`cat "$HOME/joins"`, true) != "up\nup\nset\n" {
		t.Fatal("settings re-enrolled the router or changed its identity")
	}
	t.Log("renew the certificate and check rollback")
	set("certificate", "")
	run(`cp "$VPN_DIR/config/headplane/api-key" "$HOME/key.before"`, true)
	g.Write("calls", "")
	const served = `timeout 8 openssl s_client -showcerts -connect 198.18.0.2:443 -servername "$FORM_HOSTNAME" </dev/null 2>/dev/null | sed -n '/BEGIN CERTIFICATE/,/END CERTIFICATE/p'`
	const caddySettings = `sed -E 's/[a-f0-9]{64}/HASH/g' "$VPN_DIR/config/caddy/Caddyfile"`
	if run(served, true) != cert.Chain {
		t.Fatal("initial TLS chain does not match")
	}
	settings := run(caddySettings, true)
	// Simulate a reload that returns success without changing the served pair.
	// The staged leaf is identical, so only a full-chain comparison detects this.
	stage(cert.Chain+cert.Root, cert.Key)
	g.Write("skip-reload", "")
	run("timeout 45 sh apply", false)
	g.Remove("skip-reload")
	if run(served, true) != cert.Chain {
		t.Fatal("failed reload did not keep the old chain")
	}
	stage(renewed.Chain, renewed.Key)
	g.Write("bad-tls", "")
	run("timeout 45 sh apply", false)
	g.Remove("bad-tls")
	if run(served, true) != cert.Chain || run(caddySettings, true) != settings {
		t.Fatal("Caddy did not roll back after loading an unverified candidate")
	}
	run("timeout 45 sh apply", true)
	if run(served, true) != renewed.Chain || run(caddySettings, true) != settings {
		t.Fatal("renewal must serve the new leaf and chain without changing routes or the dashboard gate")
	}
	stage(cert.Chain, renewed.Key)
	run("timeout 45 sh apply", false)
	if run(served, true) != renewed.Chain || run(filter, true) != after || run(node, true) != first {
		t.Fatal("failed pair changed TLS, forwarding or Headscale state")
	}
	run(`test ! -s "$HOME/calls"
	      cmp "$VPN_DIR/config/headplane/api-key" "$HOME/key.before"
	      sh health`, true)
	g.Write("/etc/proxcloud-app/tls/fullchain.pem", renewed.Chain)

	t.Log("rotate the dashboard key and check rollback")
	// A persistent timer checks key age after boot, even if the old key already expired.
	run(`set -a; . "$HOME/etc/proxcloud-app/env"; set +a
	key="$VPN_DIR/config/headplane/api-key"
	hs() { docker compose exec -T headscale /ko-app/headscale apikeys "$@"; }
	prefix() { cut -c 11-22 "$key"; }
	expired() { hs list -o json | jq -e --arg id "$1" --argjson now "$(date +%s)" 'any(.[]; (.prefix | contains($id)) and .expiration.seconds <= $now)' >/dev/null; }
	test "$(stat -c %a "$key")" = 600
	grep -q '^Persistent=true$' "$HOME/etc/systemd/system/headplane-key.timer"
	grep -q '^Restart=on-failure$' "$HOME/etc/systemd/system/headplane-key.service"
	old=$(prefix); cp "$key" "$HOME/key.before"
	./vpn-maintain rotate
	cmp "$key" "$HOME/key.before"
	hs expire --prefix "$old" >/dev/null
	touch -d '95 days ago' "$key"
	./vpn-maintain rotate
	! cmp -s "$key" "$HOME/key.before"
	expired "$old"
	old=$(prefix); cp "$key" "$HOME/key.before"
	touch -d '31 days ago' "$key"
	./vpn-maintain rotate
	expired "$old"
	cp "$key" "$HOME/key.before"
	touch -d '31 days ago' "$key"
	touch "$HOME/bad-owner"
	if ./vpn-maintain rotate; then exit 1; fi
	cmp "$key" "$HOME/key.before"
	rm "$HOME/bad-owner"
	./vpn-auth owner >/dev/null 2>&1
	hs list -o json | jq -e --argjson now "$(date +%s)" '[.[] | select(.expiration.seconds > $now)] | length == 1' >/dev/null
	test ! -e "$VPN_DIR/config/headplane/api-key.previous"
	test ! -e "$HOME/secret-in-argv"`, true)
}
