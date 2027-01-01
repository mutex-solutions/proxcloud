package pve

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// PeeringSetup is what the gateway command of one location is made of.
type PeeringSetup struct {
	Gateway string // the node
	Port    int    // the UDP port WireGuard listens on there
	Peers   []Tunnel
}

// PeeringScript is the gateway command: the script an operator runs as root on the one node of this location that ends
// the tunnels to the others. The portal's token may not write nodes of a fabric and does not get that right.
//
// The guard comes first and depends on no route: an nftables table of its own drops a packet to or from a remote range
// that does not pass the tunnel's interface, so nothing leaves in clear text while the tunnel is down or another route
// wins. It holds the ranges of all peers, also of those without a key, and those that a saved or running peer on the node
// still has: a location that was removed is connected until the apply. Then the fabric is staged, with every peer that has
// a key. Nothing is applied. No peer is staged while the cluster firewall lacks the DROPs of its range, because any SDN
// apply starts a staged tunnel: the portal wrote them before it showed the command and takes them away with the gateway.
// It may do that at the same moment, so a new peer is first saved without being named by the gateway, then its rules are
// looked for, and only then the gateway names it (RemoveTunnelRules is the other half). A peer that is connected already
// stays when the rules cannot be read again.
// Run again with the same values it changes nothing in Proxmox. A second run on the node waits for the first: each loads
// a guard for the peers it has read.
//
// Proxmox makes the private key and keeps it. The script never reads it. Every value is parsed and printed in the form
// of its type, so the script holds no free text.
func PeeringScript(setup PeeringSetup) (string, error) {
	if !wireNode.MatchString(setup.Gateway) || peerNode.MatchString(setup.Gateway) {
		return "", fmt.Errorf("pve tunnel: the gateway must be the name of a Proxmox node")
	}
	if setup.Port < 1 || setup.Port > 65535 {
		return "", fmt.Errorf("pve tunnel: the UDP port must be from 1 to 65535")
	}
	peers, err := canonicalTunnels(setup.Peers)
	if err != nil {
		return "", err
	}
	slices.SortFunc(peers, func(a, b Tunnel) int { return cmp.Compare(PeerNodeName(a.RemoteID), PeerNodeName(b.RemoteID)) })
	var pools, lines []string
	for i, t := range peers {
		name, key := PeerNodeName(t.RemoteID), cmp.Or(t.RemoteKey, "-")
		switch {
		case t.Port != setup.Port:
			return "", fmt.Errorf("pve tunnel: the rules for location %s open UDP port %d, and the gateway listens on %d", t.RemoteID, t.Port, setup.Port)
		case t.RemotePort < 1:
			return "", fmt.Errorf("pve tunnel: the UDP port of location %s must be from 1 to 65535", t.RemoteID)
		case i > 0 && PeerNodeName(peers[i-1].RemoteID) == name:
			return "", fmt.Errorf("pve tunnel: locations %s and %s get the same name in Proxmox", peers[i-1].RemoteID, t.RemoteID)
		case t.RemoteKey != "" && slices.ContainsFunc(peers[:i], func(o Tunnel) bool { return o.RemoteKey == t.RemoteKey }):
			return "", fmt.Errorf("pve tunnel: location %s has the public key of another one", t.RemoteID)
		}
		pools = append(pools, t.RemotePool)
		lines = append(lines, fmt.Sprintf("%s %s %s:%d %s", name, key, t.RemoteAddress, t.RemotePort, t.RemotePool))
	}
	return strings.NewReplacer("@NODE@", setup.Gateway, "@PORT@", strconv.Itoa(setup.Port), "@POOLS@", strings.Join(pools, " "),
		"@PEERS@", strings.Join(lines, "\n")).Replace(peeringScriptBody), nil
}

// Pasted as the node leg command is (legScriptBody): no tab, no exclamation mark outside single quotes, a bash of its own.
//
// The guard's file replaces the table in one transaction. One rule for each range and not a set, so that nft prints them as
// the script looks for them. "ne" and not its other spelling, for the shell it is pasted into. The clamp is for TCP over a
// path that is narrower than both ends; nft takes the smaller of both directions.
const peeringScriptBody = `# ProxCloud: the gateway of this location for connections to other locations.
# Paste into a root shell on the node @NODE@. Safe to run again. It holds no secret.
bash -c "$(cat <<'NODE_PEERING'
set -eu -o pipefail
export LC_ALL=C
PC_NODE='@NODE@'; PC_PORT='@PORT@'; PC_POOLS='@POOLS@'
# the other locations: name, public key (- when there is none yet), address and port, network range
PC_PEERS='@PEERS@'
PC_G=/etc/proxcloud/peering.nft; PC_U=/etc/systemd/system/proxcloud-peering.service; PC_API=/cluster/sdn/fabrics
stop() { echo "STOP: $*. Nothing was changed."; exit 1; }
fail() { echo "NOT IN PLACE: $*. Do not press Apply. Correct the cause, then run this command again"; exit 1; }
read_api() { pvesh get "$@" --output-format json </dev/null; }
write_api() { pvesh "$@" </dev/null >/dev/null || fail "Proxmox refused: pvesh $1 $2"; }
# the fabric in words, from the list of the fabrics ($1) and of its nodes ($2): one line for the fabric, one for the
# gateway, one for each location, and one that starts with "foreign" for each part that this command did not make
words() { perl -MJSON::PP -e '
  my ($gw, $fabrics, $nodes) = @ARGV;
  my ($f) = grep { $_->{id} eq "pcwan" } @{ decode_json($fabrics) };
  exit 0 unless $f;
  print "foreign: it is of the type $f->{protocol}\n" unless $f->{protocol} eq "wireguard";
  print "fabric ", $f->{persistent_keepalive} // 0, "\n";
  for my $n (sort { $a->{node_id} cmp $b->{node_id} } @{ decode_json($nodes) }) {
    my ($id, $role) = ($n->{node_id}, $n->{role} // "");
    if ($id eq $gw and $role eq "internal") {
      my @i;
      for (@{ $n->{interfaces} // [] }) {
        my %p = map { my ($k, $v) = split /=/, $_, 2; ($k, $v) } split /,/;
        print "foreign: the interface $p{name} of $id\n" unless $p{name} eq "pcwan";
        for (sort keys %p) { # the list that this command writes would drop any other setting
          print "foreign: the setting $_ of the interface $p{name} of $id\n" unless /^(name|listen_port|mtu|public_key)$/;
        }
        my $key = delete $p{public_key};
        print "key $key\n" if $key;
        push @i, join ",", map { "$_=$p{$_}" } sort keys %p;
      }
      print join(" ", "gateway", @i, sort map { join ",", sort split /,/ } @{ $n->{peers} // [] }), "\n";
    } elsif ($id ne $gw and $role eq "external" and $id =~ /^loc[0-9a-f]{12}$/) {
      for (@{ $n->{allowed_ips} // [] }) { # the guard takes them: as this command writes them, or not at all
        my ($ip, $len) = m{^(\d+\.\d+\.\d+\.\d+)/(\d+)$};
        print "foreign: the network range $_ of $id\n"
          unless $len and $len >= 8 and $len <= 30 and not unpack("N", pack("C4", split /\./, $ip)) % 2 ** (32 - $len);
      }
      print join(" ", "peer", $id, $n->{public_key}, $n->{endpoint}, sort @{ $n->{allowed_ips} // [] }), "\n";
    } else {
      print "foreign: the node $id\n";
    }
  }' "$PC_NODE" "$1" "$2"; }
# the names of the locations that the cluster firewall does not let be a peer now. Each needs the DROPs of what is forwarded
# from and to its range. One that is no peer with this range yet also needs the ACCEPT of its address, which the portal takes
# away before the DROPs. It fails when the rules cannot be read. They come by the pipe: there can be thousands
open_peers() {
  read_api /cluster/firewall/rules | perl -MJSON::PP -e '
  my ($port, $peers, $saved) = @ARGV;
  my $rules = do { local $/; <STDIN> };
  my %have;
  for my $r (@{ decode_json($rules) }) {
    next if not $r->{enable} or grep { length($r->{$_} // "") } qw(iface macro sport icmp-type);
    $have{join "|", map { $r->{$_} // "" } qw(type action proto dport source dest)} = 1;
  }
  for (split /\n/, $peers) {
    my ($n, $key, $address, $range) = split / /;
    $address =~ s/:.*//;
    my $peer = ($saved =~ /^gateway .*node=$n,/m and $saved =~ /^peer $n \S+ \S+ \Q$range\E$/m);
    next if $have{"forward|DROP|||$range|"} and $have{"forward|DROP||||$range"} and ($peer or $have{"in|ACCEPT|udp|$port|$address|"});
    print "$n ";
  }' "$PC_PORT" "$PC_PEERS" "$PC_HAVE"
}
# the fabric as it is saved, or with --running 1 as it was applied last
fabric() {
  local f n='[]'
  f=$(read_api $PC_API/fabric "$@") || return 1
  if [ -n "$(words "$f" '[]')" ]; then n=$(read_api $PC_API/node/pcwan "$@") || return 1; fi
  words "$f" "$n"
}

[ "$(id -u)" = 0 ] || stop "this command needs a root shell"
n=$(hostname); n=${n%%.*}
[ "$n" = "$PC_NODE" ] || stop "this is the node $n, and the command was made for $PC_NODE"
for c in pveversion pvesh perl nft ss systemctl flock; do command -v $c >/dev/null || stop "this node has no command $c"; done
v=$(pveversion | cut -d / -f 2)
[ "$(printf '%s\n' 9.3 "$v" | sort -V | head -n 1)" = 9.3 ] || stop "this node runs Proxmox VE $v, and the tunnel needs 9.3 or later"
# to the end: between its look at the fabric and its last write no other run may change the peers or the guard
exec 9>>/run/proxcloud-peering.lock
flock -w 120 9 || stop "another run of this command has not ended"
PC_HAVE=$(fabric) || stop "the SDN fabrics of this cluster could not be read"
PC_RUN=$(fabric --running 1) || stop "the applied SDN fabrics of this cluster could not be read"
a=$(printf '%s\n' "$PC_HAVE" "$PC_RUN" | sed -n 's/^foreign: //p' | sort -u | paste -sd ';' -)
[ -z "$a" ] || stop "this cluster has an SDN fabric pcwan that is not only this command's: $a"
if ip -o link show dev pcwan >/dev/null 2>&1; then
  k=$(sed -n 's/^key //p' <<< "$PC_RUN")
  [ -n "$k" ] || stop "this node has an interface pcwan already, and this command did not make it"
  [ "$(wg show pcwan public-key 2>/dev/null || true)" = "$k" ] || stop "the interface pcwan of this node does not have the key of the applied fabric, so it may be something else's"
fi
a=$(ss -H -uln "sport = :$PC_PORT") || stop "the open UDP ports of this node could not be read"
if [ -n "$a" ]; then
  [ "$(wg show pcwan listen-port 2>/dev/null || true)" = "$PC_PORT" ] || stop "UDP port $PC_PORT is used by something else on this node"
fi
# the guard keeps the traffic inside the tunnel, these rules keep it away from everybody
a=$(open_peers) || stop "the rules of the cluster firewall could not be read"
[ -z "$a" ] || stop "the cluster firewall does not have the rules that close the tunnel. Get this command from the portal again, which writes them"

# the guard before the tunnel, also for what a peer here still has: a location that was removed is connected until the apply
PC_OLD=$(printf '%s\n' "$PC_HAVE" "$PC_RUN" | sed -n 's/^peer [^ ]* [^ ]* [^ ]* //p' | tr ' ' '\n' | sort -u | grep -vxF -- "$(tr ' ' '\n' <<< "$PC_POOLS")" | paste -sd ' ' - || true)
PC_POOLS="$PC_POOLS $PC_OLD"
umask 022
mkdir -p /etc/proxcloud
{
  cat <<'GUARD'
# Written by the ProxCloud gateway command. Traffic of the other locations passes the tunnel or nothing.
table inet proxcloud_peering
delete table inet proxcloud_peering
table inet proxcloud_peering {
    chain forward {
        type filter hook forward priority -10; policy accept;
GUARD
  for p in $PC_POOLS; do
    echo "        ip daddr $p oifname ne \"pcwan\" drop"
    echo "        ip saddr $p iifname ne \"pcwan\" drop"
  done
  cat <<'GUARD'
        oifname "pcwan" tcp flags syn tcp option maxseg size set rt mtu
        iifname "pcwan" tcp flags syn tcp option maxseg size set rt mtu
    }
}
GUARD
} > $PC_G.new
nft -c -f $PC_G.new || { rm -f $PC_G.new; fail "this node does not take the rules of the guard"; }
mv $PC_G.new $PC_G
cat > $PC_U.new <<'UNIT'
# Written by the ProxCloud gateway command. Nothing requires this unit: without it the network of the node still comes up.
[Unit]
Description=ProxCloud: traffic of other locations passes the tunnel or nothing
DefaultDependencies=no
After=local-fs.target nftables.service
Before=network-pre.target
Wants=network-pre.target
[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/usr/sbin/nft -f /etc/proxcloud/peering.nft
[Install]
WantedBy=sysinit.target
UNIT
mv $PC_U.new $PC_U
# restart: a start does nothing for a unit that ran already. The table stays until the new one takes its place
systemctl daemon-reload && systemctl enable proxcloud-peering.service && systemctl restart proxcloud-peering.service || fail "the guard did not load (systemctl status proxcloud-peering.service)"
a=$(nft list table inet proxcloud_peering | tr -s '[:space:]' ' ') || fail "the guard could not be read back"
for p in $PC_POOLS; do
  for c in "ip daddr $p oifname" "ip saddr $p iifname"; do
    grep -qF -- "$c "'!= "pcwan" drop' <<< "$a" || fail "the guard does not hold $p"
  done
done

if [ -z "$(command -v wg)" ]; then
  # the package lists are read again only when they do not do: a node without a subscription cannot read all of them
  i="env DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends wireguard-tools"
  $i </dev/null || { apt-get update </dev/null || true; $i </dev/null; } || fail "the package wireguard-tools could not be installed"
fi

if [ -z "$PC_HAVE" ]; then
  write_api create $PC_API/fabric --id pcwan --protocol wireguard --persistent_keepalive 25
elif [ -z "$(grep -xF 'fabric 25' <<< "$PC_HAVE")" ]; then
  write_api set $PC_API/fabric/pcwan --protocol wireguard --persistent_keepalive 25
fi
PC_LINE=$(grep '^gateway' <<< "$PC_HAVE" || true)
# makes these locations, in the order of their names, the peers of the gateway, and no other
gateway() {
  local n i="name=pcwan,listen_port=$PC_PORT,mtu=1420" line="gateway listen_port=$PC_PORT,mtu=1420,name=pcwan" a=()
  for n in "$@"; do
    line="$line iface=pcwan,node=$n,type=external"; a+=(--peers "type=external,node=$n,iface=pcwan")
  done
  if [ -z "$PC_LINE" ]; then
    write_api create $PC_API/node/pcwan --node_id $PC_NODE --protocol wireguard --role internal --interfaces "$i" "${a[@]}"
  elif [ "$PC_LINE" = "$line" ]; then
    return 0
  else
    # the lists replace the saved ones, and an empty list has to be deleted
    [ ${#a[@]} -gt 0 ] || a=(--delete peers)
    write_api set $PC_API/node/pcwan/$PC_NODE --protocol wireguard --interfaces "$i" "${a[@]}"
  fi
  PC_LINE=$line
}
# a peer whose range changes is none until the rules of the new range were looked for. Its tunnel is down since the change
PC_TO=(); i=
for n in $(tr ' ' '\n' <<< "$PC_LINE" | sed -n 's/.*node=\([^,]*\),.*/\1/p'); do
  p=$(sed -n "s/^$n [^ ]* [^ ]* //p" <<< "$PC_PEERS")
  if [ -z "$p" ] || grep -q "^peer $n [^ ]* [^ ]* $p\$" <<< "$PC_HAVE"; then PC_TO+=("$n"); else i=1; fi
done
[ -z "$i" ] || gateway "${PC_TO[@]}"
# first the locations, then the gateway that names them, then those that nothing names any more
PC_WANT='fabric 25'; PC_JOIN=(); PC_KEEP=' '; PC_LATER=0
while read -r n k e p; do
  [ -n "$n" ] || continue
  old=$(grep "^peer $n " <<< "$PC_HAVE" || true)
  # a location whose key could not be read now keeps the one it has here
  if [ "$k" = - ]; then k=$(cut -d ' ' -f 3 <<< "$old"); fi
  if [ -z "$k" ]; then PC_LATER=$((PC_LATER + 1)); continue; fi
  if [ -z "$old" ]; then
    write_api create $PC_API/node/pcwan --node_id $n --protocol wireguard --role external --public_key "$k" --endpoint $e --allowed_ips $p
  else
    [ "$old" = "peer $n $k $e $p" ] || write_api set $PC_API/node/pcwan/$n --protocol wireguard --public_key "$k" --endpoint $e --allowed_ips $p
  fi
  PC_WANT="$PC_WANT
peer $n $k $e $p"
  PC_JOIN+=("$n"); PC_KEEP="$PC_KEEP$n "
done <<< "$PC_PEERS"
# the portal takes the rules away when it sees no location here, and it may have looked just before the writes above
PC_OPEN=$(open_peers) || fail "the rules of the cluster firewall could not be read again. No location became a peer, and those that were connected still are"
PC_TO=()
for n in "${PC_JOIN[@]}"; do [[ " $PC_OPEN" == *" $n "* ]] || PC_TO+=("$n"); done
gateway "${PC_TO[@]}"
[ -z "$PC_OPEN" ] || fail "the rules that close the tunnel went away meanwhile, so these locations are no peers in the saved tunnel: $PC_OPEN"
for n in $(sed -n 's/^peer \([^ ]*\) .*/\1/p' <<< "$PC_HAVE"); do
  [[ $PC_KEEP == *" $n "* ]] || write_api delete $PC_API/node/pcwan/$n
done

PC_HAVE=$(fabric) || fail "the fabric could not be read back"
k=$(sed -n 's/^key //p' <<< "$PC_HAVE")
[ -n "$k" ] || fail "Proxmox made no key"
[ "$(grep -v '^key ' <<< "$PC_HAVE" | sort)" = "$(printf '%s\n' "$PC_WANT" "$PC_LINE" | sort)" ] || fail "the saved fabric is not what this command wrote"
echo "The guard is loaded and the tunnel of this location is saved. Its public key, which is no secret: $k"
[ $PC_LATER = 0 ] || echo "$PC_LATER of the other locations have no key here yet. Run the command of each of them there, then get this command from the portal again and run it once more."
[ -z "$PC_OLD" ] || echo "The guard also keeps $PC_OLD, which a peer here still had. Run this command once more after the Apply to take that away."
echo "Now press Apply in the portal."
NODE_PEERING
)"
`
