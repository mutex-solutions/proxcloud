//go:build integration && guest

package integration

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/testcontainers/testcontainers-go"

	"github.com/mutex-solutions/proxcloud/internal/apps"
)

// appGuestTailscale installs the router with the publisher's own package in a guest without any network, so nothing here
// reaches Tailscale. The daemon waits for a login for ever. What joins an account is TestVPNTailscale* of internal/apps.
func appGuestTailscale(t *testing.T, bundle *apps.Bundle) {
	m := bundle.Manifest
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Minute)
	defer cancel()
	c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image: appGuestImage(t), Cmd: lbInit("systemd-sysv", "procps", "iproute2"),
			Tmpfs:              map[string]string{"/run": "", "/run/lock": ""},
			HostConfigModifier: func(h *container.HostConfig) { h.Privileged, h.NetworkMode = true, "none" },
		},
		Started: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Terminate(context.Background()) })
	g := &guestAgent{t: t, c: c}
	g.booted(ctx)
	put := func(path, content string) {
		t.Helper()
		if err := c.CopyToContainer(ctx, []byte(content), path, 0o600); err != nil {
			t.Fatalf("could not push %s", path)
		}
	}
	const role = "/opt/proxcloud-app/current/router/"
	g.run(ctx, "install -d -m700 /etc/proxcloud-app /opt/proxcloud-app /opt/proxcloud-app/current")
	put("/root/app-bundle.tar.gz", string(bundle.Archive))
	g.run(ctx, "tar -xzf /root/app-bundle.tar.gz -C /opt/proxcloud-app/current")
	// The index that the package comes from is signed by the key that the app carries.
	g.run(ctx, "sqv --keyring "+role+"tailscale.asc --cleartext --output /root/index /var/lib/apt/lists/pkgs.tailscale.com_stable_debian_dists_trixie_InRelease")

	const key = "tskey-" + "auth-kGuestCanary11CNTRL-GuestCanary22"
	apply := func(reason, networks, want string) {
		t.Helper()
		input := map[string]any{"networks": []any{"net1"}, "join": "key"}
		if reason == "install" {
			input["key"] = key
		}
		values, form, problems := m.CheckForm(input, nil)
		if len(problems) != 0 {
			t.Fatalf("fixture rejected: %v", problems)
		}
		env, err := m.Env("router", apps.Facts{ID: "app-0123456789ab", Reason: reason, Values: values,
			Prepared: map[string]string{"FORM_NETWORKS": networks, "FORM_PREPARED": "false"}})
		if err != nil {
			t.Fatal(err)
		}
		put("/etc/proxcloud-app/env", env)
		_, once := m.SecretFiles("router", form, nil)
		if once["key"] != "" {
			put("/root/key", once["key"]) // a copy from outside does not reach the tmpfs /run
			g.run(ctx, "install -d -m700 /run/proxcloud-app /run/proxcloud-app/once && mv /root/key /run/proxcloud-app/once/key")
		}
		if reason == "install" {
			appGuestCut(ctx, g, role+"apply", 3)
		}
		// The arguments of every process while it runs.
		code, out, stderr := g.sh(ctx, "apply", "sh", "-c", `umask 077
sh `+role+`apply & p=$!
while kill -0 $p 2>/dev/null; do ps axeww -o args= >> /root/seen; sleep 0.2; done
wait $p`)
		if code != 0 || !strings.Contains(out, want) || strings.Contains(out+stderr, "Canary") {
			t.Fatalf("%s: exit %d, want %q\n%s\n%s", reason, code, want, out, stderr)
		}
		g.run(ctx, "! grep -aq Canary /root/seen && rm -rf /root/seen /run/proxcloud-app/once")
	}
	healthy := func(want bool) {
		t.Helper()
		if code, _, _ := g.sh(ctx, "health", "timeout", "20s", "sh", role+"health"); (code == 0) != want || code >= 124 {
			t.Fatalf("health: exit %d, want healthy=%t", code, want)
		}
	}

	apply("install", "10.90.1.0/24 10.90.2.0/24", "gave no sign-in link")
	healthy(true)
	// The two networks touch, so the kernel holds one range. The rules in force count, not the file they came from.
	g.run(ctx, "nft list set inet proxcloud_vpn networks | grep -Fq 10.90.1.0-10.90.2.255")
	for _, live := range []string{"", "10.90.1.0/24", "10.90.1.0/24, 10.90.2.0/24, 10.90.3.0/24"} {
		g.run(ctx, "nft flush set inet proxcloud_vpn networks")
		if live != "" {
			g.run(ctx, "nft add element inet proxcloud_vpn networks '{ "+live+" }'")
		}
		healthy(false)
	}
	g.run(ctx, "nft -f /etc/proxcloud-vpn.nft")
	healthy(true)
	if status := g.run(ctx, "sh "+role+"vpn-status"); !strings.Contains(status, `"state":"NeedsLogin","hasNodeKey":false,"linkPending":false`) {
		t.Fatalf("status of a router that never joined: %s", status)
	}
	if code, out, _ := g.sh(ctx, "sign-in", "sh", role+"sign-in", "0b0f3a52-6c1e-4f6e-9d3b-0123456789ab", "open"); code != 4 || out != "" {
		t.Fatalf("sign-in without a way out: exit %d: %s", code, out)
	}
	// Its updates come with those of Debian, from the signed source alone.
	g.run(ctx, `set -e
unattended-upgrade --dry-run --debug 2>&1 | grep '^Allowed origins are' | grep -F 'origin=Tailscale,codename=trixie' | grep -Fq 'origin=Debian'
apt-cache policy tailscale | grep -Fq 'https://pkgs.tailscale.com/stable/debian trixie/main'
! grep -rq 'trusted' /etc/apt/sources.list.d`)
	g.run(ctx, "systemctl stop tailscaled")
	healthy(false)
	g.run(ctx, "systemctl start tailscaled && sleep 3")
	healthy(true)

	// A restart brings back the daemon, the rules and forwarding without a run.
	stop := 30 * time.Second
	if err := c.Stop(ctx, &stop); err != nil {
		t.Fatal(err)
	}
	if err := c.Start(ctx); err != nil {
		t.Fatal(err)
	}
	g.booted(ctx)
	g.run(ctx, "sleep 3; systemctl is-active tailscaled && test \"$(cat /proc/sys/net/ipv4/ip_forward)\" = 1")
	healthy(true)

	// Packets. The daemon gives the name tailscale0 up, and a pair with the client's end in a namespace takes it. Behind
	// the router are a and b, which were chosen, and c, which was not.
	g.run(ctx, `set -e
echo 'FLAGS="--tun=userspace-networking"' >> /etc/default/tailscaled
systemctl restart tailscaled
ip link show tailscale0 >/dev/null 2>&1 && exit 1
join() { # namespace, device of the router, its address, the namespace's address
    ip netns add $1
    ip link add $2 type veth peer name eth0 netns $1
    ip addr add $3/24 dev $2
    ip link set $2 up
    ip -n $1 addr add $4/24 dev eth0
    ip -n $1 link set eth0 up
    ip -n $1 link set lo up
    ip -n $1 route add default via $3
}
join client tailscale0 100.64.0.1 100.64.0.9
join a eth1 10.90.1.1 10.90.1.2
join b eth2 10.90.2.1 10.90.2.2
join c eth3 10.90.3.1 10.90.3.2
join peer eth4 100.64.1.1 100.64.1.9
for n in client a b c peer; do
    systemd-run --quiet --unit=echo-$n ip netns exec $n systemd-socket-activate --inetd -a -l 0.0.0.0:80 cat
done
systemd-run --quiet --unit=echo-router systemd-socket-activate --inetd -a -l 0.0.0.0:80 cat
sleep 1`)
	put("/root/ask", `exec 3<>"/dev/tcp/$1/80" && echo hello >&3 && read -t 3 -r answer <&3 && [ "$answer" = hello ]`)
	reach := func(from, to string, want bool) {
		t.Helper()
		if code, _, _ := g.sh(ctx, "reach", "ip", "netns", "exec", from, "timeout", "4", "bash", "/root/ask", to); (code == 0) != want {
			t.Fatalf("%s to %s: exit %d, want reachable=%t", from, to, code, want)
		}
	}
	// Each refusal below has a control: the same servers answer on a path that is open.
	g.run(ctx, `for to in 10.90.1.2 10.90.2.2 10.90.3.2 100.64.1.9 127.0.0.1; do timeout 4 bash /root/ask $to || { echo $to; exit 1; }; done
ip netns exec client timeout 4 bash /root/ask 127.0.0.1`)
	reach("client", "10.90.1.2", true)
	reach("client", "10.90.2.2", true)
	reach("client", "10.90.3.2", false)  // not chosen
	reach("client", "100.64.1.9", false) // no way out but the chosen networks
	reach("client", "10.90.1.1", false)  // the router itself, also by its address in a chosen network
	reach("client", "100.64.0.1", false)
	reach("a", "100.64.0.9", false) // nobody is reached from the networks
	reach("a", "10.90.3.2", false)  // and the router joins none of them to another

	// A connection that is open when its network is taken out ends, and the other one goes on.
	put("/root/hold", `exec 3<>/dev/tcp/10.90.1.2/80 4<>/dev/tcp/10.90.2.2/80
echo one >&3; read -t 3 -r x <&3; echo one >&4; read -t 3 -r y <&4
echo "$x $y" > /root/before
until [ -e /root/shrunk ]; do sleep 0.2; done
echo two >&3; read -t 3 -r x <&3 || x=none; echo two >&4; read -t 3 -r y <&4 || y=none
echo "$x $y" > /root/after`)
	g.run(ctx, `systemd-run --quiet --unit=hold ip netns exec client bash /root/hold
n=0; until [ -s /root/before ]; do n=$((n + 1)); [ $n -lt 50 ] || exit 1; sleep 0.2; done`)
	apply("settings", "10.90.2.0/24", "gave no sign-in link")
	if got := g.run(ctx, `touch /root/shrunk
n=0; until [ -s /root/after ]; do n=$((n + 1)); [ $n -lt 50 ] || exit 1; sleep 0.2; done
cat /root/before /root/after`); got != "one one\nnone two" {
		t.Fatalf("connections before and after a network was taken out: %q", got)
	}
	reach("client", "10.90.1.2", false)
	reach("client", "10.90.2.2", true)
	apply("settings", "", "gave no sign-in link")
	healthy(true)
	reach("client", "10.90.2.2", false)

	g.run(ctx, `set -e
test -z "$(journalctl --no-pager -u tailscaled -o cat _COMM=tailscaled)"
test -e /var/lib/tailscale/tailscaled.log.conf
test -z "$(find / /run -xdev -name 'tailscaled.log*.txt')"
! journalctl --no-pager --all -o export | grep -aq Canary
find / /run -xdev -type f -exec grep -aFl GuestCanary {} + > /root/found || test $? -eq 1
test ! -s /root/found || { cat /root/found; exit 1; }`)
}
