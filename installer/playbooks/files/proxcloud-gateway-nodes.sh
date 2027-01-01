#!/bin/bash
# ProxCloud: the node rules for networks with the customer's own gateway (docs/cloud-integration.md).
#
# All networks of a node share one table of known connections, and Proxmox accepts a known connection before every other
# rule. A customer who runs the gateway of a network can forge one, and with it reach another customer. These rules keep
# such networks (bridges named xfw*) apart from the node, and their connections apart from all others. A node without
# such a network is not affected.
#
# Run as root on EVERY Proxmox node, and on each node that joins later. Running it again is safe.
#   ssh root@<node> 'bash -s install' < proxcloud-gateway-nodes.sh    write the rules, load them now and at every boot
#   ssh root@<node> 'bash -s check' < proxcloud-gateway-nodes.sh      exit 0 only when the rules are loaded
#   proxcloud-gateway-nodes.sh check                                  the same on the node, from the copy install leaves
set -euo pipefail

RULES=/etc/proxcloud/gateway-nodes.nft
SELF=/usr/local/sbin/proxcloud-gateway-nodes.sh
NAME=proxcloud-gateway-nodes.service
UNIT=/etc/systemd/system/$NAME
# This line in a file says that install wrote it.
HEADER='# Written by proxcloud-gateway-nodes.sh install. Do not edit: a new install replaces it.'

# The zone rule is for IP packets only: a zone on other frames loses kernel memory. It runs before Proxmox's own zone
# chain (-310), and the first zone counts.
rules() {
  echo "$HEADER"
  cat <<'EOF'
table bridge proxcloud_xfw
delete table bridge proxcloud_xfw
table bridge proxcloud_xfw {
	chain zone {
		type filter hook prerouting priority -320; policy accept;
		meta ibrname "xfw*" meta protocol { ip, ip6 } ct zone set 65099
	}
	chain input {
		type filter hook input priority -300; policy accept;
		meta ibrname "xfw*" counter drop
	}
	chain output {
		type filter hook output priority -300; policy accept;
		meta obrname "xfw*" counter drop
	}
}
EOF
}

# nftables.service empties the whole ruleset when it stops, restarts or reloads: this unit follows it. It cannot follow the
# first start of an nftables.service that was off, or `nft flush ruleset` by hand: then `check` fails until an install.
unit() {
  cat <<EOF
$HEADER
[Unit]
Description=ProxCloud rules for networks with the customer's own gateway
After=nftables.service
PartOf=nftables.service
ReloadPropagatedFrom=nftables.service
Before=pve-guests.service

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/usr/sbin/nft -f $RULES
ExecReload=/usr/sbin/nft -f $RULES

[Install]
WantedBy=multi-user.target nftables.service
EOF
}

# The script may come on standard input, so the copy is written from what the shell has read.
self() {
  printf '#!/bin/bash\n%s\n# ProxCloud node rules. Usage: %s install|check\nset -euo pipefail\n' "$HEADER" "${SELF##*/}"
  declare -p RULES SELF NAME UNIT HEADER
  declare -f rules unit self die chain check squeeze repairable only_ours install_rules main
  echo 'main "$@"'
}

die() {
  echo "$(hostname): $*" >&2
  exit 1
}

# chain NAME: that chain from the table on standard input, on one line.
chain() {
  awk -v name="$1" '$1 == "chain" && $2 == name { on = 1 } on { $1 = $1; printf "%s ", $0 } on && $1 == "}" { on = 0 }'
}

check() {
  local have want got c s problems=()
  # -y: priorities as numbers. -s: no packet counts.
  if have=$(nft -y -s list table bridge proxcloud_xfw 2>&1); then
    for c in zone input output; do
      want=$(rules | chain "$c")
      got=$(chain "$c" <<<"$have")
      [ "$got" = "$want" ] || problems+=("chain $c is ${got:-missing}, and must be $want")
    done
    ! grep -q '^[[:space:]]*flags' <<<"$have" || problems+=("the table has a flag: $(grep '^[[:space:]]*flags' <<<"$have")")
  else
    problems+=("the table proxcloud_xfw is not loaded: $have")
  fi
  s=$(systemctl is-enabled $NAME 2>&1) || true
  [ "$s" = enabled ] || problems+=("$NAME is not enabled: $s")
  s=$(systemctl is-active $NAME 2>&1) || true
  [ "$s" = active ] || problems+=("$NAME is not active: $s")
  if [ ${#problems[@]} = 0 ]; then
    echo "$(hostname): ok, the gateway rules are loaded"
    return 0
  fi
  echo "$(hostname): NOT READY, run install on this node"
  printf '  %s\n' "${problems[@]}"
  return 1
}

squeeze() {
  awk 'NF { $1 = $1; print }'
}

# repairable TABLE: the loaded table is ours, if perhaps changed: a line of ours is in it, and no chain, set or map of
# another name.
repairable() {
  local have
  have=$(squeeze <<<"$1")
  grep -qxFf <(rules | squeeze | grep -E '^(type|meta) ') <<<"$have" &&
    sed '1d;$d' <<<"$have" | awk '
      on { if ($0 == "}") on = 0; next }
      $1 == "chain" && ($2 == "zone" || $2 == "input" || $2 == "output") { on = 1; next }
      $1 != "flags" { foreign = 1 }
      END { exit foreign }'
}

# only_ours ends the script when a file or the table that install replaces is somebody else's.
only_ours() {
  local f tables have
  for f in "$RULES" "$SELF" "$UNIT"; do
    if [ -e "$f" ] || [ -L "$f" ]; then
      grep -qxF "$HEADER" "$f" 2>/dev/null || die "$f exists, and this script did not write it. Move it away first. Nothing was changed."
    fi
  done
  tables=$(nft list tables bridge) || die "nft cannot list the tables. Nothing was changed."
  # Our rules file says who wrote the file, not who made the table that is loaded now.
  if grep -qx 'table bridge proxcloud_xfw' <<<"$tables"; then
    have=$(nft -y -s list table bridge proxcloud_xfw) || die "nft cannot list the table proxcloud_xfw. Nothing was changed."
    [ "$(squeeze <<<"$have")" = "$(rules | sed '1,/^delete table/d' | squeeze)" ] ||
      { [ -e "$RULES" ] && repairable "$have"; } ||
      die "the nftables table bridge proxcloud_xfw exists, and this script did not make it or all of it. Move what is not ours to a table of another name, then remove this one. Nothing was changed."
  fi
}

install_rules() {
  [ -d /etc/pve ] || die "no /etc/pve: this is not a Proxmox node. Nothing was changed."
  only_ours
  local tmp
  tmp=$(mktemp -d)
  # shellcheck disable=SC2064
  trap "rm -rf '$tmp'" EXIT
  rules >"$tmp/rules"
  unit >"$tmp/unit"
  self >"$tmp/self"
  nft -c -f "$tmp/rules" || die "nft refuses the rules. Nothing was changed."
  install -D -m 644 "$tmp/rules" "$RULES"
  install -D -m 755 "$tmp/self" "$SELF"
  install -D -m 644 "$tmp/unit" "$UNIT"
  systemctl daemon-reload
  systemctl enable $NAME
  systemctl restart $NAME
  check
}

main() {
  case "${1:-}" in
    install | check) ;;
    *)
      echo "usage: ${SELF##*/} install|check" >&2
      exit 2
      ;;
  esac
  [ "$(id -u)" = 0 ] || die "run this as root"
  command -v nft >/dev/null || die "nft is missing"
  if [ "$1" = install ]; then install_rules; else check; fi
}

main "$@"
