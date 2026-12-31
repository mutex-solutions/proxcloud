package pve

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// WireScript is the wire command: the script an operator runs as root on a node that shall carry physical machines
// (docs/metal-a.md, "Set up the wire on a node"). It makes the wire bridge on the given port and keeps the bridge out
// of connection tracking. Without that rule a machine opens closed ports of VMs of any project: Proxmox tracks all
// bridges in one zone and accepts a known connection before every other rule, so one forged frame on the wire is enough.
//
// A bridge that fails to load the rule comes up all the same, so the guard that the script installs is the one place
// that decides: rule there, or loaded and read back, or the wire is closed. It runs before and after the bridge comes
// up, which includes boot and every network reload, and every 15 seconds. It can be the start hook of a port VM too.
//
// The names are checked and mtu is a number, so the script holds no free text.
func WireScript(node, bridge, port string, mtu int) (string, error) {
	switch {
	case !wireNode.MatchString(node):
		return "", fmt.Errorf("node must be the name of a Proxmox node")
	case !wireBridge.MatchString(bridge):
		return "", fmt.Errorf("the wire bridge must be a letter, then letters, digits and _, 2 to 15 characters")
	case !wirePort.MatchString(port) || port == bridge:
		return "", fmt.Errorf("port must be the network interface of the node that leads to the machines")
	case mtu < 1280 || mtu > 9216:
		return "", fmt.Errorf("the MTU must be between 1280 and 9216")
	}
	return strings.NewReplacer("@NODE@", node, "@BR@", bridge, "@PORT@", port, "@MTU@", strconv.Itoa(mtu), "@GUARD@\n", wireGuard(bridge, port)).Replace(wireScriptBody), nil
}

var (
	wireNode   = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)
	wireBridge = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]{1,14}$`) // as wire.bridge of the site file
	wirePort   = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.-]{0,14}$`)
)

// wireGuard is /usr/local/sbin/proxcloud-wire-guard without its first line. A network reload brings a closed bridge up
// for a moment, before its post-up line: the drop on the port holds then. The guard never brings the bridge up: a
// network reload, a boot or the wire command does, once the cause is gone.
func wireGuard(bridge, port string) string {
	return strings.NewReplacer("@BR@", bridge, "@PORT@", port).Replace(`# Written by the ProxCloud wire command. Exit 0: frames on @BR@ are not connection-tracked. Else @BR@ is set down.
# With the arguments of a Proxmox hookscript (VMID, phase) it checks before the start of a VM and refuses it.
[ -z "$2" ] || [ "$2" = pre-start ] || exit 0
say() { logger -s -t proxcloud-wire -p "daemon.$1" -- "$2"; }
# the chain holds this one rule, before the tracking (-200). nft prints -300 as dstnat
rule() {
  timeout 5 nft list chain bridge proxcloud-wire prerouting 2>/dev/null | tr -s '[:space:]' ' ' |
    grep -qE '\{ type filter hook prerouting priority (dstnat|-300); policy accept; (meta )?ibrname "@BR@" notrack \} \}'
}
open() { tc filter del dev @PORT@ ingress pref 1 protocol all matchall 2>/dev/null; exit 0; }
if rule; then echo "OK: the rule of @BR@ is loaded"; open; fi
if timeout 5 nft -f /etc/proxcloud-wire.nft && rule; then
  if [ -e /sys/class/net/@BR@ ]; then
    say crit "the rule of @BR@ was lost and is loaded again. A machine can have left open connections behind: docs/metal-a.md, \"When the rule was lost\""
  fi
  open
fi
timeout 5 ip link set @BR@ down
tc qdisc add dev @PORT@ clsact 2>/dev/null
tc filter replace dev @PORT@ ingress pref 1 protocol all matchall action drop
say crit "the rule of @BR@ cannot be loaded, so @BR@ is set down and its machines are cut off"
exit 1
`)
}

const wireScriptBody = `# ProxCloud: the wire bridge of this node, for physical machines.
# Paste into a root shell on the node. Safe to run again.
bash -c "$(cat <<'NODE_WIRE'
set -eu -o pipefail
shopt -s nullglob
PC_F=/etc/network/interfaces.d/zz-proxcloud-wire; PC_G=/usr/local/sbin/proxcloud-wire-guard
stop() { echo "STOP: $*. Nothing was changed."; exit 1; }
fail() { ip link set @BR@ down 2>/dev/null || true; echo "NOT IN PLACE: $*. No machine can use @BR@. Correct the cause, then run this command again"; exit 1; }
# the addresses of an interface, without the one that every interface makes for itself
addresses() { ip -o addr show dev "$1" | awk '$4 !~ /^fe80:/ {print $4}' | xargs; }
put() { cat > "$3"; chmod "$2" "$3"; mv "$3" "$1"; }
n=$(uname -n)
[ "${n%%.*}" = '@NODE@' ] || stop "this is the node ${n%%.*}, and the command was made for @NODE@"
for c in nft ip tc ifup systemctl logger flock; do command -v $c >/dev/null || stop "this node has no command $c"; done
grep -Eq '^[[:space:]]*source[[:space:]]+/etc/network/interfaces\.d/\*[[:space:]]*$' /etc/network/interfaces || stop "/etc/network/interfaces does not have the line: source /etc/network/interfaces.d/*"
[ -e /sys/class/net/@PORT@ ] || stop "this node has no interface @PORT@"
[ -e /sys/class/net/@PORT@/bridge ] && stop "@PORT@ is a bridge itself: name the network card, bond or VLAN interface that leads to the machines"
a=$(addresses @PORT@) || stop "the addresses of @PORT@ could not be read"
[ -z "$a" ] || stop "@PORT@ has the address $a, so this node uses it for itself"
for u in /sys/class/net/@PORT@/upper_*; do
  [ "${u##*/upper_}" = @BR@ ] || stop "@PORT@ belongs to ${u##*/upper_} already"
done
if [ -e "$PC_F" ]; then
  a=$(awk '$1 == "iface" || $1 == "bridge-ports" {print $2}' "$PC_F" | xargs)
  [ "$a" = '@BR@ @PORT@' ] || stop "$PC_F is a wire with another bridge or port ($a). Undo it first (docs/metal-a.md)"
elif [ -e /sys/class/net/@BR@ ]; then
  stop "this node has an interface @BR@ already, and this command did not make it"
fi
if [ -e /sys/class/net/@BR@ ]; then
  a=$(addresses @BR@) || stop "the addresses of @BR@ could not be read"
  [ -z "$a" ] || stop "@BR@ has the address $a. The wire has none"
fi
# what is written but not applied yet: any use of the two names in another file, but for a port that is only listed
a=$(awk -v br=@BR@ -v port=@PORT@ -v own="$PC_F" 'FILENAME == own || $1 ~ /^#/ { next }
  $1 == "iface" { mine = $2 == port; if (mine && $4 ~ /^(manual)?$/) next }
  mine && $1 == "address" { print FILENAME ": " $0; next }
  $1 ~ /^(auto|allow-hotplug)$/ { for (i = 2; i <= NF; i++) if ($i == port) $i = "" }
  { for (i = 1; i <= NF; i++) if ($i == br || $i == port) { print FILENAME ": " $0; next } }' /etc/network/interfaces /etc/network/interfaces.d/*)
[ -z "$a" ] || stop "@BR@ or @PORT@ is used in another file already: $(echo $a)"
[ "$(cat /sys/class/net/@PORT@/mtu)" -ge @MTU@ ] || stop "@PORT@ has an MTU below @MTU@. Set the MTU of @PORT@ in the Proxmox network settings, apply, then run this again"

umask 022
put /etc/proxcloud-wire.nft 644 /etc/proxcloud-wire.nft.new <<'RULE'
# Written by the ProxCloud wire command. Frames of physical machines are tracked and filtered where they enter the
# network of their project, not on the wire. One step, safe to load again.
table bridge proxcloud-wire
delete table bridge proxcloud-wire
table bridge proxcloud-wire {
    chain prerouting {
        type filter hook prerouting priority -300; policy accept;
        meta ibrname "@BR@" notrack
    }
}
RULE
{ echo '#!/bin/bash'; cat <<'GUARD'; } | put "$PC_G" 755 "$PC_G.new"
@GUARD@
GUARD
put /etc/systemd/system/proxcloud-wire.service 644 /etc/systemd/system/proxcloud-wire.new <<'UNIT'
[Unit]
Description=ProxCloud wire: load the rule of @BR@, or set @BR@ down
[Service]
Type=oneshot
ExecStart=/usr/local/sbin/proxcloud-wire-guard
TimeoutStartSec=30
# the guard writes to the journal itself, and a run without a finding leaves no line
StandardError=null
LogLevelMax=notice
UNIT
put /etc/systemd/system/proxcloud-wire.timer 644 /etc/systemd/system/proxcloud-wire.new <<'UNIT'
[Unit]
Description=ProxCloud wire: check the rule of @BR@ every 15 seconds
[Timer]
OnCalendar=*:*:0/15
AccuracySec=1s
[Install]
WantedBy=timers.target
UNIT
# the rule and its check first, the bridge last
"$PC_G" || fail "the rule was not loaded"
systemctl daemon-reload && systemctl enable --now proxcloud-wire.timer && systemctl start proxcloud-wire.service || fail "the check does not run (systemctl status proxcloud-wire.service)"
put "$PC_F" 644 /etc/network/.proxcloud-wire.new <<'WIRE'
# Written by the ProxCloud wire command. No address: the node takes no part in the wire.
auto @BR@
iface @BR@ inet manual
    bridge-ports @PORT@
    bridge-stp off
    bridge-fd 0
    bridge-vlan-aware yes
    bridge-vids 2-4094
    mtu @MTU@
    ipv6-addrgen no
    pre-up /usr/local/sbin/proxcloud-wire-guard
    post-up /usr/local/sbin/proxcloud-wire-guard || ip link set @BR@ down
WIRE
flock -w 120 /run/network/.lock true || fail "a network reload has not ended"
# ifup of one bridge leaves a port down that has a stanza of its own, as Proxmox writes one for each card
ifup @BR@ && ip link set @PORT@ up || fail "@BR@ did not come up"
[ -e /sys/class/net/@BR@/lower_@PORT@ ] || fail "@PORT@ is not a port of @BR@"
[ "$(cat /sys/class/net/@BR@/bridge/vlan_filtering)" = 1 ] || fail "@BR@ is not VLAN-aware"
[ -z "$(ip -o addr show dev @BR@)" ] || fail "@BR@ has an address"
"$PC_G" >/dev/null || fail "the rule was not loaded"
ip link show dev @BR@ up | grep -q . || fail "@BR@ is down"
echo "The wire bridge @BR@ on @PORT@ is up, and its rule is loaded and checked every 15 seconds. This opens no port and does not qualify the node: test it, then qualify it (docs/metal-a.md)."
NODE_WIRE
)"
`
