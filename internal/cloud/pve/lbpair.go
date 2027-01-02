package pve

// lbpair.go — a load balancer on two appliances. keepalived runs VRRPv3 between them, unicast over the tenant NIC
// (net0), both in state BACKUP with equal priority and nopreempt: the one that holds the public addresses keeps them
// until it fails. Those addresses (VIPs) live on the public NIC (net1), which has no address of its own and no
// cloud-init config. Both appliances run the same HAProxy config, bound to the VIPs. Written for keepalived 2.3.x
// (Debian 13 ships 2.3.3, Ubuntu 26.04 2.3.4) and checked with `keepalived -t` on both
// (test/integration/lb_keepalived_test.go).

import (
	"context"
	"fmt"
	"maps"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// LBKeepalived is one appliance's side of the pair.
type LBKeepalived struct {
	RouterID    int    // virtual_router_id, 1 to 255
	Self, Peer  string // the two appliances' tenant addresses; no Peer: the appliance is alone (lbNoPeer)
	TenantIface string // net0 in the guest
	PublicIface string // net1 in the guest
	VIPs        []string
	Prefix      int    // the public network's prefix length
	Gateway     string // the public network's gateway: replies from a VIP leave through it
}

const (
	lbCheckScript  = "/usr/local/sbin/proxcloud-lb-check"
	lbNotifyScript = "/usr/local/sbin/proxcloud-lb-notify"
	lbStateFile    = "/run/proxcloud-lb.state"
	// lbVIPTable is the routing table of traffic from a VIP: its default route is the public gateway, while the
	// main table keeps the tenant gateway for the appliance's own traffic (apt at first boot).
	lbVIPTable = 100
	// lbPlaceholderVIP stands in when a pair serves no address: keepalived refuses an instance without one in
	// virtual_ipaddress (2.3.3 and 2.3.4: "No VIP specified", spike S1). On loopback it answers nobody.
	lbPlaceholderVIP = "192.0.2.1/32 dev lo"
	// lbNoPeer is the unicast peer of an appliance that has none: the first of a pair until the second is built,
	// or the one a replace left. It hears no advert, so it becomes master and holds the addresses, and its own
	// adverts reach no keepalived: they are addressed to a loopback address, which no host takes from a NIC and no
	// router forwards. What is on the tenant network meanwhile follows the appliance's routes. With a default
	// route through the tenant NIC, which an appliance has, one advert a second goes to the tenant gateway's
	// Ethernet address alone, and the gateway drops it; no other host of the network is sent it. With no such
	// route the kernel asks for 127.0.0.1 by ARP once a second and nothing leaves but that request, which no host
	// answers. Leaving unicast_peer out is not the way: keepalived 2.3 then
	// falls back to multicast (and -t refuses the file), and multicast adverts meet every VRRP instance of the
	// network with the same router id, a tenant's own among them (lbRouterID is one of 255). When the peer comes
	// the config names it and keepalived reloads, which keeps its state and the addresses
	// (test/integration/lb_lone_test.go).
	lbNoPeer = "127.0.0.1"
)

var lbIfaceRe = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,15}$`)

// RenderKeepalived renders keepalived.conf for one appliance. Every value is checked here, since it comes from a
// stored row and from the guest: an address must parse, an interface name must be a plain name.
func RenderKeepalived(k LBKeepalived) (string, error) {
	if k.Peer == "" {
		k.Peer = lbNoPeer
	}
	self, err1 := netip.ParseAddr(k.Self)
	peer, err2 := netip.ParseAddr(k.Peer)
	switch {
	case err1 != nil || err2 != nil || !self.Is4() || !peer.Is4() || self == peer:
		return "", fmt.Errorf("keepalived: bad tenant addresses %q and %q", k.Self, k.Peer)
	case !lbIfaceRe.MatchString(k.TenantIface) || !lbIfaceRe.MatchString(k.PublicIface) || k.TenantIface == k.PublicIface:
		return "", fmt.Errorf("keepalived: bad interfaces %q and %q", k.TenantIface, k.PublicIface)
	case k.RouterID < 1 || k.RouterID > 255:
		return "", fmt.Errorf("keepalived: virtual router id %d out of range", k.RouterID)
	}
	var vips []netip.Addr
	for _, v := range k.VIPs {
		a, err := netip.ParseAddr(v)
		if err != nil || !a.Is4() {
			return "", fmt.Errorf("keepalived: bad address %q", v)
		}
		vips = append(vips, a)
	}
	var gw netip.Addr
	if len(vips) > 0 {
		var err error
		if gw, err = netip.ParseAddr(k.Gateway); err != nil || !gw.Is4() || k.Prefix < 1 || k.Prefix > 32 {
			return "", fmt.Errorf("keepalived: bad public gateway %q or prefix %d", k.Gateway, k.Prefix)
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, `global_defs {
  router_id proxcloud-lb
  vrrp_version 3
  enable_script_security
  script_user root
}

vrrp_script proxcloud_haproxy {
  script "%s"
  interval 1
  fall 2
  rise 2
}

vrrp_instance lb {
  state BACKUP
  interface %s
  virtual_router_id %d
  priority 100
  advert_int 1
  nopreempt
  unicast_src_ip %s
  unicast_peer {
    %s
  }
  check_unicast_src
  garp_master_refresh 5
  track_interface {
    %s
  }
  track_script {
    proxcloud_haproxy
  }
`, lbCheckScript, k.TenantIface, k.RouterID, self, peer, k.PublicIface)
	// One address in virtual_ipaddress, the rest excluded from the advert: a VRRPv3 advert carries at most a
	// few dozen addresses, and keepalived needs at least one there (S1).
	b.WriteString("  virtual_ipaddress {\n")
	if len(vips) == 0 {
		b.WriteString("    " + lbPlaceholderVIP + "\n")
	} else {
		fmt.Fprintf(&b, "    %s/%d dev %s\n", vips[0], k.Prefix, k.PublicIface)
	}
	b.WriteString("  }\n")
	if len(vips) > 1 {
		b.WriteString("  virtual_ipaddress_excluded {\n")
		for _, v := range vips[1:] {
			fmt.Fprintf(&b, "    %s/%d dev %s\n", v, k.Prefix, k.PublicIface)
		}
		b.WriteString("  }\n")
	}
	if len(vips) > 0 {
		// Replies from a VIP leave through the public NIC; keepalived needs the preference stated (S1).
		b.WriteString("  virtual_rules {\n")
		for _, v := range vips {
			fmt.Fprintf(&b, "    from %s/32 table %d preference %d\n", v, lbVIPTable, lbVIPTable)
		}
		b.WriteString("  }\n  virtual_routes {\n")
		fmt.Fprintf(&b, "    %s dev %s scope link table %d\n", netip.PrefixFrom(vips[0], k.Prefix).Masked(), k.PublicIface, lbVIPTable)
		fmt.Fprintf(&b, "    default via %s dev %s table %d\n", gw, k.PublicIface, lbVIPTable)
		b.WriteString("  }\n")
	}
	fmt.Fprintf(&b, "  notify %s\n}\n", lbNotifyScript)
	return b.String(), nil
}

// lbPairFiles are what keepalived needs besides its config, written with every config change.
func lbPairFiles(publicIface string) map[string]string {
	return map[string]string{
		// The standby's HAProxy binds VIPs it does not hold; rp_filter loose, as a reply's route and its
		// request's interface may differ.
		lbSysctlFile: "net.ipv4.ip_nonlocal_bind = 1\nnet.ipv4.conf.all.rp_filter = 2\nnet.ipv4.conf.default.rp_filter = 2\n",
		// No cloud-init config names the public NIC, so nothing else brings its link up.
		lbDropIn: "[Service]\nExecStartPre=/usr/sbin/ip link set dev " + publicIface + " up\n",
		// The track script: HAProxy's master answers and has a worker, and the first address the config binds is
		// listened on. A stopped HAProxy, or one that runs without the balancer's listeners (another config than
		// the file: drill N3-3, the address stayed on it for 25 s), puts the appliance in FAULT, and the peer takes
		// over. One bind and no process names keep it cheap: keepalived runs it every second. A config with no
		// listener binds nothing to look for, and one an apply put in place in the last ten seconds is still being
		// loaded (haproxyReload sets its time): the listeners are not asked for meanwhile.
		//
		// The master is asked up to lbWorkerTries times, 0.2 s apart: at a reload it execs itself and its socket
		// refuses connections meanwhile (measured: about 10 ms with HAProxy 3.2, about 70 ms with 3.0, on an idle
		// config), so one question was one failed run at a push that met it, and with "fall 2" a second one would
		// have moved the addresses (drill Q1-o1 of v0.11.1: one failed run on the master at its reload). A reload
		// that is over within 0.6 s costs no failed run now. An HAProxy that is really gone fails each run 0.6 s later
		// than before, and the address moves that much later, less than one interval: keepalived starts a run every
		// interval whatever the last one took, and a run that is not done within the interval counts as failed, so
		// the tries must end inside it.
		lbCheckScript: "#!/bin/sh\n" + lbWorkerFn +
			"n=0\nuntil worker; do\n  n=$((n+1))\n  [ $n -lt " + strconv.Itoa(lbWorkerTries) + " ] || exit 1\n  sleep 0.2\ndone\n" +
			"[ $(( $(date +%s) - $(stat -c %Y " + haproxyConfig + " 2>/dev/null || echo 0) )) -ge 10 ] || exit 0\n" +
			"b=$(awk '$1==\"bind\" && $2 !~ /^unix@/{print $2; exit}' " + haproxyConfig + " 2>/dev/null)\n" +
			"[ -n \"$b\" ] || exit 0\ncase \"$b\" in :*) b=\"0.0.0.0$b\" ;; esac\n" +
			"ss -Hltn | awk '{print $4}' | grep -qxF -e \"$b\"\n",
		// keepalived calls it with TYPE NAME STATE PRIORITY; the portal reads the state back. By a rename, as the
		// product's own files reach the appliance (lbKeepalivedApply): the read never meets an empty state file.
		lbNotifyScript: "#!/bin/sh\necho \"$3\" > " + lbStateFile + ".$$ && mv -f " + lbStateFile + ".$$ " + lbStateFile + "\n",
		// The image's own upgrade restarts systemd-networkd. An Ubuntu image has a file for every NIC nobody configures
		// (dracut's zzzz-dracut-default.network, DHCP), so the networkd that starts sets the public NIC up afresh: it
		// took keepalived's address away, the pair moved and the open connections were cut (lab, 2026-12-29). And
		// wherever it configures a NIC, the tenant's too, it deletes the rules and routes it did not make, the VIPs'
		// among them. So the public NIC is none of its business, by a file that sorts before netplan's and cloud-init's,
		// and what others made stays. networkd reads both when it starts: a push tells it nothing, as a running networkd
		// that hands a NIC over could clear it.
		lbNetworkdNIC:  "[Match]\nName=" + publicIface + "\n\n[Link]\nUnmanaged=yes\n",
		lbNetworkdConf: "[Network]\nManageForeignRoutes=no\nManageForeignRoutingPolicyRules=no\n",
		// The packages are upgraded by the image's own timers, and what an upgrade does to a running service is said
		// here. HAProxy's own package reloads it. needrestart restarts whatever still runs a library that was replaced (on
		// Ubuntu; on Debian it only lists that, unless its automatic mode is set): HAProxy is reloaded instead, which runs
		// the new files and lets open connections end by themselves, and only while its master runs old ones, or an old
		// worker with an open connection would bring a reload at every run of apt. keepalived and the UDP service, which is
		// keepalived too, are left alone. keepalived's own package restarts it, which moves the addresses: not on the
		// appliance that holds them. A pass reports replaced files still in use and refreshes the standby only
		// (RefreshStandby); a reload alone does not pick up keepalived's new binary or libraries.
		lbRestartHAProxy: "#!/bin/sh\ngrep -q ' /usr/.*(deleted)$' /proc/$(systemctl show -p MainPID --value haproxy.service)/maps || exit 0\n" +
			"S=" + haproxyState + "\n" + haproxySaveState + "systemctl reload haproxy.service\n",
		lbNeedrestart: "$nrconf{override_rc}{qr(^(keepalived|" + lvsService + ")\\.service$)} = 0;\n",
		lbPolicy: "#!/bin/sh\n" + lbStandbyFn + `case "$1 $2" in keepalived*restart) standby ` + publicIface + ` || exit 101 ;; esac
exit 0
`,
	}
}

// LBPairFilesDigest is what the support files add to the hash of a keepalived config: a release that changes one
// pushes it again.
func LBPairFilesDigest(publicIface string) string {
	files := lbPairFiles(publicIface)
	var b strings.Builder
	for _, k := range slices.Sorted(maps.Keys(files)) {
		b.WriteString(k + "\n" + files[k])
	}
	return b.String()
}

// lbWorkerTries is how often the track script asks HAProxy's master before a run fails (lbPairFiles).
const lbWorkerTries = 4

// lbWorkerFn defines worker(): HAProxy's master answers and has a worker. A subshell, as serving() is.
const lbWorkerFn = "worker() ( out=$(echo 'show proc' | socat -t1 - UNIX-CONNECT:/run/haproxy-master.sock 2>/dev/null) && echo \"$out\" | grep -qw worker )\n"

const (
	lbSysctlFile = "/etc/sysctl.d/90-proxcloud-lb.conf"
	lbDropIn     = "/etc/systemd/system/keepalived.service.d/proxcloud.conf"
	// What keeps the image's own upgrades off the addresses and the open connections (lbPairFiles).
	lbNetworkdNIC    = "/etc/systemd/network/05-proxcloud-lb.network"
	lbNetworkdConf   = "/etc/systemd/networkd.conf.d/proxcloud-lb.conf"
	lbNeedrestart    = "/etc/needrestart/conf.d/proxcloud-lb.conf"
	lbRestartHAProxy = "/etc/needrestart/restart.d/haproxy.service"
	lbPolicy         = "/usr/sbin/policy-rc.d" // Debian's: a package's script asks it before it touches a service
	// Never infer standby from a missing notification or an address read that failed. Check both again in the
	// guest just before a restart: the last pass's role can be stale, and a notification can lag the address.
	lbStandbyFn = `standby() (
  addrs=$(ip -o -4 addr show dev "$1") && [ -z "$addrs" ] && [ "$(cat ` + lbStateFile + ` 2>/dev/null)" = BACKUP ]
)
`
	// Both keepalived processes write their own pid files. A package upgrade replaces the mapped inode; a
	// config reload leaves it mapped. Report only the units that actually need a new process.
	lbStaleFn = `stale() (
  for unit in keepalived ` + lvsService + `; do
    pid=$(cat /run/$unit.pid 2>/dev/null) || continue
    grep -q ' /usr/.*(deleted)$' /proc/"$pid"/maps 2>/dev/null && echo "$unit"
  done
)
`
	// lbKeepalivedApply runs after the files are written: keepalived checks the new config before it is moved in, and
	// a running keepalived reloads, which keeps its state; a stopped one is started. It answers 0 only when
	// keepalived runs after the change: only then is the config's hash recorded.
	//
	// Every file is written beside its place, as <path>.new, and moved in here by a rename, with root as its owner
	// and its final mode already set. The agent's write truncates a file and fills it, and creates it with mode
	// 0666: written onto its place, the track script keepalived runs every second was empty or half there for a
	// moment at every push (seen empty twice by a read every 4 s on the lab, drill Q1-o2 of v0.11.1), and writable
	// by anyone until the chmod. A reader now sees the file of before or the new one. Nothing reads a name that
	// ends in .new: systemd and sysctl take *.conf only.
	//
	// It opens as HAProxy's apply does: sshd off for good (lbNoSSH), and nothing touched while dpkg is at work on
	// keepalived's own package (lbPkgGateKeepalived).
	lbKeepalivedApply = lbNoSSH + lbPkgGateKeepalived + `set -e
F=/etc/keepalived/keepalived.conf
put() { m=$1; shift; for f; do chown root:root $f.new; chmod $m $f.new; [ $f = $F ] || mv -f $f.new $f; done; }
put 0755 ` + lbCheckScript + ` ` + lbNotifyScript + ` ` + lbRestartHAProxy + ` ` + lbPolicy + `
put 0644 ` + lbSysctlFile + ` ` + lbDropIn + ` ` + lbNetworkdNIC + ` ` + lbNetworkdConf + ` ` + lbNeedrestart + ` $F
sysctl -q -p ` + lbSysctlFile + `
systemctl daemon-reload
keepalived -t -f $F.new
mv $F.new $F
systemctl enable -q keepalived
if systemctl is-active -q keepalived; then systemctl reload keepalived; else systemctl start keepalived; fi
n=0
until systemctl is-active -q keepalived; do
  n=$((n+1))
  [ $n -lt 10 ] || { echo "keepalived does not run after the change" >&2; exit 1; }
  sleep 0.5
done
[ "$(stat -c %a:%U:%G $F)" = 644:root:root ]`
)

// lbPairInstall is the pair's own install line; a single appliance keeps haproxyInstall (C13).
var lbPairInstall = lbInstallScript("haproxy socat keepalived iproute2")

// lbPairReady: the pair's packages, as lbReadyScript has it.
var lbPairReady = lbReadyScript("haproxy socat keepalived", "haproxy.service keepalived.service")

// PushPairHAProxy installs config on an appliance of a pair, and the pair's packages first if the image lacks them.
// As PushHAProxy, nil means the running HAProxy was seen to serve config.
func (s *Service) PushPairHAProxy(ctx context.Context, node string, vmid int, config string, certs ...LBCertFile) (certsWritten int, err error) {
	if err := s.lbReady(ctx, node, vmid, lbPairReady, lbPairInstall); err != nil {
		return 0, err
	}
	return s.swapHAProxy(ctx, node, vmid, config, certs)
}

// PushKeepalived writes keepalived's config and support files on an appliance of a pair and (re)loads it. A config
// keepalived -t refuses leaves the running one in place.
func (s *Service) PushKeepalived(ctx context.Context, node string, vmid int, config, publicIface string) error {
	if !lbIfaceRe.MatchString(publicIface) {
		return fmt.Errorf("keepalived: bad interface %q", publicIface)
	}
	if err := s.lbReady(ctx, node, vmid, lbPairReady, lbPairInstall); err != nil {
		return err
	}
	exit, _, stderr, err := s.C.GuestRun(ctx, node, vmid, guestTimeout, "mkdir", "-p", "/etc/systemd/system/keepalived.service.d", "/etc/keepalived",
		"/etc/systemd/network", "/etc/systemd/networkd.conf.d", "/etc/needrestart/conf.d", "/etc/needrestart/restart.d")
	if err != nil {
		return err
	}
	if exit != 0 {
		return fmt.Errorf("keepalived: %s", strings.TrimSpace(stderr))
	}
	files := lbPairFiles(publicIface)
	files["/etc/keepalived/keepalived.conf"] = config
	for _, path := range slices.Sorted(maps.Keys(files)) { // beside its place: lbKeepalivedApply moves each one in
		if err := s.C.GuestWriteFile(ctx, node, vmid, path+".new", files[path]); err != nil {
			return err
		}
	}
	exit, _, stderr, err = s.C.GuestRun(ctx, node, vmid, guestTimeout, "sh", "-c", lbKeepalivedApply)
	switch {
	case err != nil:
		return err
	case exit == lbBusyExit:
		return ErrLBPackageBusy
	case exit != 0:
		return fmt.Errorf("keepalived did not take the change: %s", strings.TrimSpace(stderr))
	}
	return nil
}

// StopKeepalived makes an appliance give up the VIPs at once: keepalived sends a priority 0 advert on its way out,
// and the peer takes over after the skew time, about 0.6 s (the planned switch of a replace).
func (s *Service) StopKeepalived(ctx context.Context, node string, vmid int) error {
	exit, _, stderr, err := s.C.GuestRun(ctx, node, vmid, guestTimeout, "systemctl", "stop", "keepalived")
	if err != nil {
		return err
	}
	if exit != 0 {
		return fmt.Errorf("stop keepalived: %s", strings.TrimSpace(stderr))
	}
	return nil
}

// RefreshStandby picks up deferred keepalived updates after the peer has taken over. A change of role, a
// package still being configured or a service already refreshed leaves nothing to do until the next pass. It returns
// once the restarted services say that they are back, so a state read right after it does not meet them starting.
func (s *Service) RefreshStandby(ctx context.Context, node string, vmid int, publicIface string) error {
	if !lbIfaceRe.MatchString(publicIface) {
		return fmt.Errorf("keepalived: bad interface %q", publicIface)
	}
	script := lbPkgSettledFn + lbStandbyFn + lbStaleFn + lvsServingFn + `back() (
  for unit in $units; do
    if [ "$unit" = keepalived ]; then grep -qxE 'BACKUP|MASTER' ` + lbStateFile + ` || exit 1; continue; fi
    (lvsserving) >/dev/null 2>&1
    [ $? != 1 ] || exit 1
  done
)
pkgsettled keepalived || exit 0
units=$(stale)
[ -n "$units" ] || exit 0
for unit in $units; do
  conf=/etc/keepalived/keepalived.conf
  [ "$unit" != ` + lvsService + ` ] || conf=` + lvsConfig + `
  keepalived -t -f "$conf" || exit 1
done
standby ` + publicIface + ` || exit 0
systemctl try-restart $units || exit 1
n=0
until back; do
  n=$((n+1))
  [ $n -lt 20 ] || { echo "$units not back after the restart" >&2; exit 1; }
  sleep 0.5
done`
	exit, _, stderr, err := s.C.GuestRun(ctx, node, vmid, guestTimeout, "sh", "-c", script)
	if err != nil {
		return err
	}
	if exit != 0 {
		return fmt.Errorf("refresh standby: %s", strings.TrimSpace(stderr))
	}
	return nil
}

// VRRPState is one appliance as the guest says it is.
type VRRPState struct {
	State           string // MASTER, BACKUP, FAULT, STOPPED (keepalived not running), UNKNOWN
	HAProxy         bool   // HAProxy's master has a worker
	HoldsVIP        bool   // the public NIC carries a VIP
	Serving         bool   // HAProxy listens on every bind of its config (lbServingFn)
	DrainCurrent    bool   // only a drain read compares live backends with the files
	KeepalivedStale bool   // the VRRP or UDP service still runs a replaced binary or library
	// What the appliance's files hash to, "" when the guest did not say (sha256, "-" for a missing file): the
	// HAProxy config, the VRRP keepalived's config, and the LVS files as LVSHash sums them. A pass compares them
	// with what it recorded: a hash in a row says the appliance runs that file only while the file is still there
	// (spike of v0.11.1, SP-2: a config edited by hand stayed, since only "listeners are served" was asked).
	HAProxySum, KeepalivedSum, LVSSum string
	LVS                               bool // the UDP service serves every listener of its config (lvsServingFn)
	// LVSDiffers: it serves them, and the kernel's table holds a connection limit, a weight, an algorithm or a
	// persistence timeout differently from the config (lvsdrift): a change that is not loaded, not a service that is
	// down.
	LVSDiffers bool
	// CertFiles says what is wrong with the certificate files the read was asked about (lbCertFaults), "" when
	// nothing is or nothing was asked.
	CertFiles string
}

// ReadVRRPState asks an appliance for its VRRP state, whether HAProxy runs, whether it holds the first VIP, whether
// HAProxy serves the config on disk, what its config files hash to, and whether its UDP service serves its config.
// With certs, the certificate files HAProxy's config names, the same command says whether each is on the appliance
// as a push leaves it (HAProxyServing has why); without, the command is the one of before.
func (s *Service) ReadVRRPState(ctx context.Context, node string, vmid int, vip string, certs ...LBCertFile) (VRRPState, error) {
	return s.readVRRPState(ctx, node, vmid, vip, false, certs...)
}

// ReadVRRPDrainState checks the running backends in the same guest command.
// A failed or interrupted check withholds only the optional acknowledgment.
func (s *Service) ReadVRRPDrainState(ctx context.Context, node string, vmid int, vip string, certs ...LBCertFile) (VRRPState, error) {
	return s.readVRRPState(ctx, node, vmid, vip, true, certs...)
}

func (s *Service) readVRRPState(ctx context.Context, node string, vmid int, vip string, drain bool, certs ...LBCertFile) (VRRPState, error) {
	holds := "v=0"
	if a, err := netip.ParseAddr(vip); err == nil && a.Is4() {
		holds = "ip -o -4 addr show | grep -qF ' " + a.String() + "/' && v=1 || v=0"
	}
	script := lbServingFn + lbWorkerFn + lvsServingFn + lvsSumFn + lbStaleFn + "sum() { [ -f $1 ] && sha256sum < $1 | cut -c1-64 || echo -; }\n" +
		"s=$(cat " + lbStateFile + " 2>/dev/null); systemctl is-active -q keepalived || s=STOPPED; " +
		// serving and lvsserving run in a subshell: their loops use variables of their own, and lvsserving's is v,
		// which is the answer to "holds the address" here (with a UDP listener the holder read as holding nothing).
		"worker && h=1 || h=0; " + holds + "; (serving) >/dev/null 2>&1 && c=1 || c=0; (lvsserving) >/dev/null 2>&1; case $? in 0) l=1 ;; 2) l=2 ;; *) l=0 ;; esac; " +
		"old=$(stale); echo \"${s:-UNKNOWN} $h $v $c $(sum " + haproxyConfig + ") $(sum /etc/keepalived/keepalived.conf) $(lvssum) $l${old:+ stale}\""
	if drain {
		script += lbDrainRead
	}
	if len(certs) > 0 {
		script = lbCertStateFn + script + "; certstate"
	}
	exit, out, stderr, err := s.C.GuestRun(ctx, node, vmid, guestTimeout, "sh", "-c", script)
	if err != nil {
		return VRRPState{}, err
	}
	if exit != 0 {
		return VRRPState{}, fmt.Errorf("vrrp state: %s", strings.TrimSpace(stderr))
	}
	line, files, _ := strings.Cut(strings.TrimSpace(out), "\n")
	st := ParseVRRPState(line)
	if drain {
		if proof, rest, _ := strings.Cut(files, "\n"); proof == "drain-current" {
			st.DrainCurrent, files = true, rest
		}
	}
	_, st.CertFiles = lbCertFaults(files, certs)
	return st, nil
}

// ParseVRRPState reads the line ReadVRRPState's script prints.
func ParseVRRPState(out string) VRRPState {
	f := strings.Fields(out)
	st := VRRPState{State: "UNKNOWN"}
	if len(f) == 9 && f[8] == "stale" {
		st.KeepalivedStale, f = true, f[:8]
	}
	if len(f) == 4 || len(f) == 8 {
		switch f[0] {
		case "MASTER", "BACKUP", "FAULT", "STOP", "STOPPED":
			st.State = f[0]
		}
		st.HAProxy, st.HoldsVIP, st.Serving = f[1] == "1", f[2] == "1", f[3] == "1"
	}
	if len(f) == 8 {
		st.HAProxySum, st.KeepalivedSum, st.LVSSum, st.LVS, st.LVSDiffers = f[4], f[5], f[6], f[7] == "1" || f[7] == "2", f[7] == "2"
	}
	if st.State == "STOP" {
		st.State = "STOPPED"
	}
	return st
}

// LBIfaces names the guest's interfaces of net0 and net1, matched by MAC through the guest agent.
func (s *Service) LBIfaces(ctx context.Context, node string, vmid int) (tenant, public string, err error) {
	cfg, err := s.C.GetVMConfig(ctx, node, vmid)
	if err != nil {
		return "", "", err
	}
	ifs, err := s.C.AgentNetworkInterfaces(ctx, node, vmid)
	if err != nil {
		return "", "", fmt.Errorf("%w: %v", ErrLBNotReady, err)
	}
	byMAC := map[string]string{}
	for _, i := range ifs {
		byMAC[strings.ToLower(i.HardwareMAC)] = i.Name
	}
	tenant, public = byMAC[strings.ToLower(nicMAC(cfg.Str("net0")))], byMAC[strings.ToLower(nicMAC(cfg.Str("net1")))]
	if !lbIfaceRe.MatchString(tenant) || !lbIfaceRe.MatchString(public) {
		return "", "", fmt.Errorf("%w: the guest does not show both NICs yet", ErrLBNotReady)
	}
	return tenant, public, nil
}

// SDNZoneOf says whether bridge is an SDN vnet, and the type of its zone ("simple", "vlan", "evpn", ...).
func (s *Service) SDNZoneOf(ctx context.Context, bridge string) (zoneType string, vnet bool, err error) {
	vnets, err := s.C.ListSDNVnets(ctx)
	if err != nil {
		return "", false, err
	}
	i := slices.IndexFunc(vnets, func(v SDNVnet) bool { return v.Vnet == bridge })
	if i < 0 {
		return "", false, nil
	}
	zones, err := s.C.ListSDNZones(ctx)
	if err != nil {
		return "", true, err
	}
	for _, z := range zones {
		if z.Zone == vnets[i].Zone {
			return z.Type, true, nil
		}
	}
	return "", true, nil
}
