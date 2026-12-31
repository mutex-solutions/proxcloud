//go:build integration

package integration

import (
	"os"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
)

// TestWireScript runs the wire command of a Metal node, as the API generates it, and the undo of the docs on Proxmox's
// own ifupdown2 and a real nftables. There is no systemd here: a fake records what the command asks of it. That the
// rule keeps a forged frame out of the firewall of Proxmox is not shown here.
func TestWireScript(t *testing.T) {
	gen := func(bridge, port string, mtu int) string {
		t.Helper()
		s, err := pve.WireScript("n1", bridge, port, mtu)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	doc, err := os.ReadFile("../../docs/metal-a.md")
	if err != nil {
		t.Fatal(err)
	}
	_, rest, _ := strings.Cut(string(doc), "<!-- metal wire: undo -->\n```sh\n")
	undo, _, ok := strings.Cut(rest, "```\n")
	if !ok {
		t.Fatal("docs/metal-a.md has no undo of the wire")
	}
	lib, err := os.ReadFile("testdata/node-leg.sh")
	if err != nil {
		t.Fatal(err)
	}
	node := startNode(t, map[string]string{"lib": string(lib), "undo": undo, "wire": gen("vmbr9", "bmp77", 1450), "vmbr0": gen("vmbr0", "bmp77", 1450),
		"uplink": gen("vmbr9", "eth9", 1450), "vnet": gen("vmbr9", "vmbr0", 1450), "gone": gen("vmbr9", "eno7", 1450), "jumbo": gen("vmbr9", "bmp77", 9000)})
	runOnNode(t, node, `
mkdir /run/bin; export PATH=/run/bin:$PATH; echo n1 > /run/name; touch /run/systemctl
printf '#!/bin/sh\ncat /run/name\n' > /run/bin/uname; printf '#!/bin/sh\necho "$*" >> /run/systemctl\n' > /run/bin/systemctl; printf '#!/bin/sh\nshift; echo "$*" >> /run/log\n' > /run/bin/logger; chmod 755 /run/bin/*
G=/usr/local/sbin/proxcloud-wire-guard; F=/etc/network/interfaces.d/zz-proxcloud-wire; mkdir -p /etc/pve/local/qemu-server
up() { ip -o link show dev vmbr9 up | grep -c vmbr9 || true; }
# a machine whose switch sends a frame of its VLAN 77 every millisecond, and a port VM on that VLAN
for n in machine vm; do ip netns add $n; ip netns exec $n sysctl -qw net.ipv6.conf.all.disable_ipv6=1 net.ipv6.conf.default.disable_ipv6=1; done
ip link add bmp77 type veth peer name eth0 netns machine; ip -n machine link set eth0 up
ip link add tap9 type veth peer name eth0 netns vm; sysctl -qw net.ipv6.conf.tap9.disable_ipv6=1; ip -n vm link set eth0 up
send() { ip netns exec machine python3 -c 'import socket, time
s = socket.socket(socket.AF_PACKET, socket.SOCK_RAW); s.bind(("eth0", 0))
while True:
    try: s.send(b"\xff" * 6 + b"\x02\xbb\0\0\0\1\x81\0\0\x4d\x88\xb5" + bytes(50))
    except OSError: pass # the link is not up yet
    time.sleep(.001)' & SENDER=$!; }
seen() { ip netns exec vm cat /sys/class/net/eth0/statistics/rx_packets; }
boot
# a small kernel may come without the drop of tc; the bridge is down all the same
DROPS=0; if tc qdisc add dev tap9 clsact && tc filter add dev tap9 ingress matchall action drop; then DROPS=1; tc qdisc del dev tap9 clsact; fi

# refused, and nothing changed
all() { ls -R /etc/network /usr/local/sbin /etc/systemd/system; ls -d /sys/class/net/* /sys/class/net/*/upper_*; nft list tables; }
no() { all > /run/before; if leg "$1"; then echo "did not stop: $2"; exit 1; fi
  grep -q "^STOP: .*$2.*Nothing was changed\.$" /run/out || { echo "want a STOP with '$2'"; cat /run/out; exit 1; }
  all | diff /run/before -; eq systemctl "$(cat /run/systemctl)" ""; }
echo n2.example > /run/name; no wire "this is the node n2, and the command was made for n1"; echo n1.example > /run/name
no gone "no interface eno7"; no vnet "vmbr0 is a bridge itself"; no uplink "eth9 belongs to vmbr0 already"; no vmbr0 "an interface vmbr0 already"; no jumbo "an MTU below 9000"
ip addr add 192.0.2.9/24 dev bmp77; no wire "bmp77 has the address 192.0.2.9/24"; ip addr del 192.0.2.9/24 dev bmp77
ip link add bond7 type bond; ip link set bmp77 down; ip link set bmp77 master bond7; no wire "belongs to bond7"; ip link del bond7
ip link add link bmp77 name bmp77.5 type vlan id 5; no wire "belongs to bmp77.5"; ip link del bmp77.5
for x in 'iface vmbr8\n\tbridge-ports eno3 bmp77' 'iface bmp77 inet manual\n\taddress 192.0.2.9/24' 'iface bmp77 inet static' 'auto vmbr9'; do
  printf "$x\n" > /etc/network/interfaces.d/own; no wire "used in another file already: /etc/network/interfaces.d/own: "
done
printf 'auto bmp77\niface bmp77 inet manual\n\tmtu 1500\n' > /etc/network/interfaces.d/own # as Proxmox lists each card
no undo "no wire of the command"

# the wire, and again without an interruption
leg wire; eq up "$(up)" 1; eq addresses "$(ip -o addr show dev vmbr9)" ""; eq mtu "$(cat /sys/class/net/vmbr9/mtu)" 1450; $G | grep -q "^OK"
eq systemctl "$(xargs < /run/systemctl)" "daemon-reload enable --now proxcloud-wire.timer start proxcloud-wire.service"
ip link set tap9 master vmbr9 up; bridge vlan del dev tap9 vid 1; bridge vlan add dev tap9 vid 77 pvid untagged
passes() { local a end=$((SECONDS+10)); a=$(seen); until [ "$(seen)" -gt "$a" ]; do [ $SECONDS -lt $end ] || return 1; sleep .05; done; }
send; passes
calm() { ip monitor link > /run/events & local m=$!; sleep .3; "$@"; sleep .3; kill $m; if grep -E 'vmbr9: <([A-Z]+,)*MULTICAST>|bmp77@[^ ]+ <([A-Z]+,)*MULTICAST>|tap9.*nomaster|Deleted' /run/events; then exit 1; fi; passes; }
calm leg wire; calm reload; [ ! -e /run/log ]

# the rule is lost while the bridge is up: loaded again, with an alarm. By a reload too
nft delete table bridge proxcloud-wire; $G; $G | grep -q "^OK"; grep -q "crit.*was lost" /run/log; passes
nft flush ruleset; reload; $G | grep -q "^OK"; passes

# the rule cannot be loaded: closed, and no frame passes while a reload brings the bridge up again
nft delete table bridge proxcloud-wire; cp /etc/proxcloud-wire.nft /run/rule; echo broken > /etc/proxcloud-wire.nft
if $G 1 pre-start; then exit 1; fi; eq up "$(up)" 0; sleep .2; before=$(seen); $G 1 post-stop
for i in 1 2 3; do reload; eq up "$(up)" 0; done; [ $DROPS = 0 ] || eq "frames that passed" "$(($(seen)-before))" 0
# the cause is gone: the guard loads the rule and leaves the bridge down, the command opens the wire
cp /run/rule /etc/proxcloud-wire.nft; $G; eq up "$(up)" 0; leg wire; eq up "$(up)" 1; reload; passes

# a node that starts with a broken rule
nft delete table bridge proxcloud-wire; echo broken > /etc/proxcloud-wire.nft; ip link del vmbr9; reload; eq up "$(up)" 0; cp /run/rule /etc/proxcloud-wire.nft
if [ -e /sys/class/net/vmbr9/lower_bmp77 ]; then ip link set tap9 master vmbr9; fi; leg wire; eq up "$(up)" 1

# undo, only without a VM
cp $F /run/f; no2() { if leg undo; then exit 1; fi; grep -q "^STOP: .*$1" /run/out; cmp $F /run/f; eq up "$(up)" 1; }
no2 "tap9 is still connected"; ip link set tap9 nomaster
echo "net1: virtio=02:BB:00:00:00:01,bridge=vmbr9,tag=77" > /etc/pve/local/qemu-server/100.conf; no2 "still name vmbr9: .*100.conf"; sed -i s/vmbr9/vmbr90/ /etc/pve/local/qemu-server/100.conf
leg undo; [ ! -e /sys/class/net/vmbr9 ]; eq files "$(ls $F $G /etc/proxcloud-wire.nft /etc/systemd/system/proxcloud-wire.* 2>/dev/null || true)" ""
eq tables "$(nft list tables | grep -c proxcloud || true)" 0; tail -n 2 /run/systemctl | xargs | grep -qx "disable --now proxcloud-wire.timer daemon-reload"
reload; [ ! -e /sys/class/net/vmbr9 ]; kill $SENDER; echo "tc: $DROPS"`)
}
