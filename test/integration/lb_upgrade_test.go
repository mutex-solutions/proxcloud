//go:build integration && guest

package integration

import (
	"context"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
)

// lbNetworkdGuest gives the guest of lbLoneNet the networkd of an appliance: netplan's file for the tenant NIC, and
// for the public NIC, which nobody configures, the file Ubuntu's initrd leaves for every such NIC (dracut 110,
// zzzz-dracut-default.network; there it matches by kind, and a veth has one). The container has no udev, which networkd
// waits for: its word that the two NICs are ready is written by hand.
//
// Member m1 echoes on port 5001 for as long as the connection stands (in perl: socat has libssl, and needrestart would
// restart the member with HAProxy), and /root/kept is a client that keeps one: a line
// each 100 ms, "ok" for each that came back, and it ends with the first that did not.
const lbNetworkdGuest = `set -e
mkdir -p /run/udev/data /run/systemd/network
for n in pub0 ten0; do echo I:1 > /run/udev/data/n$(cat /sys/class/net/$n/ifindex); done
printf '[Match]\nName=ten0\n\n[Network]\nAddress=10.77.0.5/24\n\n[Route]\nGateway=10.77.0.1\nMetric=500\n' > /run/systemd/network/10-netplan-ten0.network
printf '[Match]\nName=pub0\n\n[Network]\nDHCP=yes\n\n[DHCPv4]\nClientIdentifier=mac\nRequestOptions=17\n\n[DHCPv6]\nRequestOptions=59 60\n' > /run/systemd/network/zzzz-dracut-default.network
systemctl start systemd-networkd
cat > /root/member <<'EOF'
use IO::Socket::INET; $SIG{CHLD} = "IGNORE";
my $l = IO::Socket::INET->new(LocalPort => 5001, Listen => 9, ReuseAddr => 1) or die $!;
while (my $c = $l->accept) { if (!fork) { while (<$c>) { print $c $_ } exit } close $c }
EOF
systemd-run -q --unit=lb-keep-m1 ip netns exec m1 perl /root/member
cat > /root/kept <<'EOF'
use IO::Socket::INET; $| = 1;
my $s = IO::Socket::INET->new(PeerAddr => "203.0.113.10:5001", Timeout => 3) or die "no connection\n";
$SIG{ALRM} = sub { die "no answer in 3 s\n" };
for (my $n = 1; ; $n++) { alarm 3; print $s "$n\n"; my $r = <$s>; defined $r && $r eq "$n\n" or die "cut\n"; print "ok\n"; select undef, undef, undef, 0.1; }
EOF`

// The appliance that holds the addresses goes through what the image's own upgrades do to it, and nothing moves and no
// open connection is cut (lab, 2026-12-29: an unattended upgrade restarted systemd-networkd, which took the public NIC
// over; the address went to the other appliance; the same run restarted HAProxy). A real guest of each image, with the
// distribution's systemd-networkd, keepalived, HAProxy, dpkg and needrestart; the network and the peer are those of
// TestLBFirstApplianceServesAlone.
//
// networkd runs before the product's first push and has the public NIC, as on a pair of an earlier release. Shown: the
// push itself moves nothing, and networkd restarted after it leaves state, address, rule, table and the connection;
// the distribution's own apt hook after a new libssl gives a reload on Ubuntu, once, and HAProxy runs the new library;
// Debian's hook only lists what runs old files when nobody answers it, and there needrestart's automatic mode gives that
// reload; the scripts dpkg runs at an upgrade of HAProxy and of keepalived restart neither. Then the controls, each
// without the product's file: needrestart restarts HAProxy and cuts the connection, keepalived's package restarts it
// where the appliance is not the holder, and networkd takes the address away.
func TestLBUpgradesLeaveTheHolder(t *testing.T) {
	for _, image := range []string{"debian:trixie", "ubuntu:26.04"} {
		t.Run(image, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
			defer cancel()
			c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
				ContainerRequest: testcontainers.ContainerRequest{
					Image:      lbImage(image),
					Cmd:        lbInit("systemd-sysv", "procps", "iproute2", "socat", "keepalived", "haproxy", "needrestart"),
					Privileged: true,
					Tmpfs:      map[string]string{"/run": "", "/run/lock": ""},
				},
				Started: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = c.Terminate(context.Background()) })
			g := &guestAgent{t: t, c: c, runs: map[int]*guestRun{}}
			g.booted(ctx)
			srv := httptest.NewServer(g)
			defer srv.Close()
			ps, err := pve.NewService(pve.Config{APIURL: srv.URL, TokenID: "t", Secret: "s"}, "svc", "pc-")
			if err != nil {
				t.Fatal(err)
			}
			g.run(ctx, lbLoneNet)
			g.run(ctx, lbNetworkdGuest)
			// until waits for a command of the guest's to answer 0.
			until := func(what, cmd string) {
				t.Helper()
				for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(300 * time.Millisecond) {
					if code, _, _ := g.sh(ctx, "until", "sh", "-c", cmd); code == 0 {
						return
					} else if time.Now().After(deadline) {
						_, out, _ := g.sh(ctx, "diag", "sh", "-c", "networkctl list --no-pager; ip -o -4 addr; ip rule; ip route show table 100; cat /run/peer.state /root/kept.log | tail -5; journalctl -u keepalived -u haproxy -u systemd-networkd --no-pager | tail -40")
						t.Fatalf("%s\n%s", what, out)
					}
				}
			}
			until("networkd does not have the public NIC: the guest is not the lab's", "networkctl list --no-legend pub0 | grep -q configuring")

			const vip = "203.0.113.10"
			side := func(self, peer string) string {
				t.Helper()
				conf, err := pve.RenderKeepalived(pve.LBKeepalived{RouterID: 42, Self: self, Peer: peer, TenantIface: "ten0", PublicIface: "pub0",
					VIPs: []string{vip}, Prefix: 24, Gateway: "203.0.113.1"})
				if err != nil {
					t.Fatal(err)
				}
				return conf
			}
			conf := side("10.77.0.5", "10.77.0.6")
			haproxy := pve.RenderHAProxyOn(pve.LBSpec{
				Listeners: []pve.LBListener{{Port: 5001, Protocol: "tcp", Pool: "keep"}},
				Pools: []pve.LBPool{{Name: "keep", Protocol: "tcp", Algorithm: "roundrobin",
					Members: []pve.LBMember{{ServerID: "101", Port: 5001, Weight: 1, Address: "10.77.0.11"}}}},
			}, []string{vip})
			if err := ps.PushKeepalived(ctx, "n1", 100, conf, "pub0"); err != nil {
				t.Fatal(err)
			}
			if _, err := ps.PushPairHAProxy(ctx, "n1", 100, haproxy); err != nil {
				t.Fatal(err)
			}
			const master = `[ "$(cat /run/proxcloud-lb.state)" = MASTER ]`
			until("the appliance did not take the address", master+" && ip -o -4 addr show dev pub0 | grep -q ' "+vip+"/'")
			peerConf := strings.NewReplacer("/usr/local/sbin/proxcloud-lb-check", "/usr/local/sbin/peer-check",
				"/usr/local/sbin/proxcloud-lb-notify", "/usr/local/sbin/peer-notify").Replace(side("10.77.0.6", "10.77.0.5"))
			if err := c.CopyToContainer(ctx, []byte(peerConf), "/root/peer.conf", 0o644); err != nil {
				t.Fatal(err)
			}
			g.run(ctx, "ip netns exec peer keepalived -f /root/peer.conf -p /run/peer.pid -r /run/peer-vrrp.pid -c /run/peer-checkers.pid")
			until("the peer is no standby", "grep -qx BACKUP /run/peer.state")

			const (
				pids    = "systemctl show -p MainPID --value haproxy keepalived | tr '\\n' ' '"
				reloads = `echo 'show proc' | socat - /run/haproxy-master.sock | awk '$2=="master"{print $3}'`
				// A library of HAProxy's is replaced as dpkg replaces one: a new file under the name. Then what apt runs at its end.
				newLib = `l=$(awk '/libssl/{print $6; exit}' /proc/$(systemctl show -p MainPID --value haproxy)/maps); cp $l $l.new && mv $l.new $l && grep -q "$l (deleted)" /proc/$(systemctl show -p MainPID --value haproxy)/maps`
				// The image's own hook, as an unattended upgrade ends with it (needrestart's dpkg hook leaves the mark), and
				// needrestart in the automatic mode an operator may choose.
				hook   = `mkdir -p /run/needrestart && touch /run/needrestart/unpacked && DEBIAN_FRONTEND=noninteractive sh -c "$(apt-config dump DPkg::Post-Invoke | sed -n 's/^DPkg::Post-Invoke:: "\(.*\)";$/\1/p')" 2>&1`
				auto   = "DEBIAN_FRONTEND=noninteractive needrestart -r a 2>&1"
				oldLib = "grep -c 'libssl.*(deleted)' /proc/$(systemctl show -p MainPID --value haproxy)/maps || true"
				open   = "systemctl reset-failed lb-kept 2>/dev/null; systemctl stop lb-kept 2>/dev/null; systemd-run -q --unit=lb-kept sh -c 'exec ip netns exec pub perl /root/kept > /root/kept.log 2>&1'; sleep 1; systemctl is-active lb-kept"
			)
			holds := func() string {
				return g.run(ctx, "cat /run/proxcloud-lb.state; ip -o -4 addr show dev pub0 | awk '{print $4}'; ip rule show table 100; ip route show table 100; journalctl -u keepalived --no-pager | grep -c Entering")
			}
			g.run(ctx, open)
			before, procs := holds(), g.run(ctx, pids)
			if !strings.Contains(before, "from "+vip+" lookup 100") || !strings.Contains(before, "default via 203.0.113.1 dev pub0") {
				t.Fatalf("the holder before: %s", before)
			}
			// kept: everything is as it was, and the client's connection answers still, some seconds on.
			kept := func(when string) {
				t.Helper()
				n, _ := strconv.Atoi(g.run(ctx, "grep -c ok /root/kept.log"))
				time.Sleep(5 * time.Second) // longer than the 3.6 s after which the peer takes over
				after, _ := strconv.Atoi(g.run(ctx, "grep -c ok /root/kept.log"))
				if got := holds(); got != before || after < n+10 || g.run(ctx, "cat /run/peer.state") != "BACKUP" || g.run(ctx, pids) != procs {
					t.Fatalf("%s: the holder is\n%s\nwant\n%s\nthe kept connection: %d answers, then %d (%s); processes %s, want %s; the peer is %s\n%s", when, got, before,
						n, after, g.run(ctx, "tail -n1 /root/kept.log"), g.run(ctx, pids), procs, g.run(ctx, "cat /run/peer.state"), g.run(ctx, "journalctl -u keepalived -u haproxy -u systemd-networkd --no-pager | tail -30"))
				}
			}

			if err := ps.PushKeepalived(ctx, "n1", 100, conf, "pub0"); err != nil {
				t.Fatal(err)
			}
			kept("the push of the files to a holder")
			g.run(ctx, "systemctl restart systemd-networkd")
			kept("networkd restarted")
			g.run(ctx, "systemctl restart systemd-networkd")
			kept("networkd restarted again")
			if got := g.run(ctx, "networkctl list --no-legend | awk '$2==\"pub0\"||$2==\"ten0\"{print $2, $NF}' | sort | tr '\\n' ' '"); got != "pub0 unmanaged ten0 configured" {
				t.Fatalf("networkd has %s", got)
			}

			g.run(ctx, newLib)
			had := g.run(ctx, reloads)
			apt := hook
			if image == "debian:trixie" {
				said := g.run(ctx, hook)
				kept("Debian's hook after a new library")
				if now := g.run(ctx, reloads); now != had || !strings.Contains(said, "haproxy.service") {
					t.Fatalf("Debian's hook is to list HAProxy and leave it alone (docs/cloud-integration.md says so): %s reloads, then %s\n%s", had, now, said)
				}
				apt = auto
			}
			said := g.run(ctx, apt)
			until("HAProxy still runs the library that was replaced:\n"+said, `[ "$(`+oldLib+`)" = 0 ]`)
			kept("needrestart after a new library")
			once := g.run(ctx, reloads)
			g.run(ctx, apt) // the old worker lives on with the open connection, and has the old library
			if again := g.run(ctx, reloads); once == had || again != once {
				t.Fatalf("HAProxy's master counts %s reloads, %s after needrestart ran and %s after it ran again: want one more, and no other\n%s", had, once, again, said)
			}
			// Replace the executable's inode as an upgrade would. Neither the package nor a refresh requested
			// on an out-of-date standby read may restart the holder.
			g.run(ctx, "cp -p /usr/sbin/keepalived /usr/sbin/keepalived.new && mv /usr/sbin/keepalived.new /usr/sbin/keepalived")
			g.run(ctx, "dpkg-reconfigure -fnoninteractive haproxy && dpkg-reconfigure -fnoninteractive keepalived")
			refresh := func() {
				t.Helper()
				if err := ps.RefreshStandby(ctx, "n1", 100, "pub0"); err != nil {
					t.Fatal(err)
				}
			}
			refresh()
			if st, err := ps.ReadVRRPState(ctx, "n1", 100, vip); err != nil || !st.KeepalivedStale || !st.HoldsVIP {
				t.Fatalf("pending upgrade on the holder: %+v, %v", st, err)
			}
			kept("the packages' own scripts and a stale standby read")

			// The controls.
			g.run(ctx, "rm /etc/needrestart/restart.d/haproxy.service")
			g.run(ctx, newLib)
			g.run(ctx, apt)
			until("control: needrestart alone did not cut the connection", "! systemctl is-active -q lb-kept")
			until("the appliance did not take the address again", master+" || grep -qx MASTER /run/peer.state")
			// A failed listener moves the address without restarting keepalived. Once it recovers as standby,
			// the deferred upgrade runs, exactly once. Never fake BACKUP while the address is still here.
			const pid = "systemctl show -p MainPID --value keepalived"
			was := g.run(ctx, pid)
			g.run(ctx, "systemctl stop haproxy")
			until("the peer did not take over", "grep -qx MASTER /run/peer.state && grep -qx FAULT /run/proxcloud-lb.state")
			g.run(ctx, "systemctl start haproxy")
			const backup = "grep -qx BACKUP /run/proxcloud-lb.state && grep -qx MASTER /run/peer.state"
			until("the former holder is not on standby", backup)
			refresh()
			if got := g.run(ctx, "cat /run/proxcloud-lb.state"); got != "BACKUP" { // the pass reads the state right after
				t.Fatalf("the refresh returned while keepalived was %q", got)
			}
			until("the refreshed standby did not come back", backup)
			now := g.run(ctx, pid)
			if st, err := ps.ReadVRRPState(ctx, "n1", 100, vip); err != nil || st.KeepalivedStale || st.HoldsVIP || now == was {
				t.Fatalf("deferred upgrade: pid %s to %s, %+v, %v", was, now, st, err)
			}
			refresh()
			if g.run(ctx, pid) != now {
				t.Fatal("the up-to-date standby restarted again")
			}
			g.run(ctx, "dpkg-reconfigure -fnoninteractive keepalived")
			if g.run(ctx, pid) == now {
				t.Fatal("control: keepalived's package did not restart it on an appliance that is no holder: its fixes would never run")
			}
			// The peer goes, so that the address is this appliance's again.
			g.run(ctx, "kill $(cat /run/peer.pid)")
			until("the appliance did not take the address without its peer", master+" && ip rule | grep -q 'from "+vip+" lookup 100'")
			g.run(ctx, "rm /etc/systemd/network/05-proxcloud-lb.network /etc/systemd/networkd.conf.d/proxcloud-lb.conf; systemd-run -q --unit=lb-addr-watch sh -c 'exec ip monitor address dev pub0 > /root/addr.log 2>&1'; sleep 1; systemctl restart systemd-networkd")
			until("control: networkd left the address alone without the files", "grep -q 'Deleted.* "+vip+"/' /root/addr.log")
		})
	}
}
