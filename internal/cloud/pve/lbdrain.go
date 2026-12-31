package pve

// Renaming the files precedes the reload. A worker can still be live behind
// unchanged binds and virtual servers. Check HAProxy's server identities and
// addresses, and reject any IPVS destination not in the matching UDP pool.
// Keepalived removes unhealthy destinations, so require at least one usable
// destination per virtual server, not every configured one. No guest state
// is changed, and a failed check must not fail the normal VRRP state read.
const lbDrainRead = `
(
  state=$(echo 'show servers state' | socat -t1 - /run/haproxy/admin.sock) || exit 1
  printf '%s\n' "$state" | awk '
    FILENAME != "-" {
      if ($1=="backend") backend=$2
      if ($1=="server") want[backend,$2]=$3
      next
    }
    FNR==1 { if ($0!="1") exit 1; next }
    FNR==2 {
      if ($1!="#") exit 1
      for (i=2; i<=NF; i++) col[$i]=i-1
      b=col["be_name"]; s=col["srv_name"]; a=col["srv_addr"]; p=col["srv_port"]
      if (!b || !s || !a || !p) exit 1
      header=1; next
    }
    NF {
      if (want[$b,$s] != ($a ":" $p)) exit 1
      delete want[$b,$s]
    }
    END { if (!header) exit 1; for (k in want) exit 1 }
  ' ` + haproxyConfig + ` - || exit 1
  conf=` + lvsConfig + `
  if [ -f "$conf" ]; then
    awk '
      function key(ip, port, a) {
        split(ip,a,"."); return sprintf("%02X%02X%02X%02X:%04X",a[1],a[2],a[3],a[4],port)
      }
      FILENAME==ARGV[1] {
        if ($1=="virtual_server") { v=key($2,$3); ready[v]=0 }
        if ($1=="real_server") want[v,key($2,$3)]=1
        next
      }
      $1=="UDP" { v=$2; if (!(v in ready)) exit 1; next }
      $1!="->" { v=""; next }
      v!="" {
        if (!want[v,$2]) exit 1
        if ($4+0>0) ready[v]=1
      }
      END { for (v in ready) if (!ready[v]) exit 1 }
    ' "$conf" /proc/net/ip_vs || exit 1
  elif [ -e /proc/net/ip_vs ]; then
    awk '$1=="UDP" {exit 1}' /proc/net/ip_vs || exit 1
  fi
  echo drain-current
) 2>/dev/null || :`
