package pve

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// fakePvesh holds the saved and the running fabrics as Proxmox does: an internal node gets a key for its interface, a
// list that is sent replaces the one before, and a peer must name a node that is there.
const fakePvesh = `#!/usr/bin/perl
use strict; use JSON::PP; my $d = $ENV{FAKE};
my $js = JSON::PP->new->canonical;
sub slurp { open my $f, "<", "$d/$_[0]" or return; local $/; <$f> }
my ($cmd, $path, @a) = @ARGV; my %o;
if ($cmd ne "get" and -e "$d/pause") { open my $p, ">", "$d/paused"; select undef, undef, undef, 0.02 while -e "$d/pause" }
while (@a) { my $k = shift @a; $k =~ s/^--// or die "bad option $k\n"; push @{ $o{$k} }, shift @a }
my $s = $js->decode(slurp($o{running} ? "running" : "saved") || '{"fabrics":{},"nodes":{}}');
if ($cmd eq "get") {
  die "unreadable\n" if -e "$d/unreadable";
  if ($path eq "/cluster/firewall/rules") {
    print slurp("rules") || "[]";
    rename "$d/rules-later", "$d/rules";
    rename "$d/unreadable-later", "$d/unreadable";
    exit;
  }
  if ($path eq "/cluster/sdn/fabrics/fabric") { print $js->encode([ values %{ $s->{fabrics} } ]); exit }
  die "no fabric\n" unless $path eq "/cluster/sdn/fabrics/node/pcwan" and $s->{fabrics}{pcwan};
  print $js->encode([ values %{ $s->{nodes} } ]); exit;
}
open my $w, ">>", "$d/writes"; print $w join(" ", @ARGV), "\n"; close $w;
die "refused\n" if -e "$d/refuse";
unlink "$d/rules" if -e "$d/removal";
my $keep = sub { my $x = shift; for my $k (keys %o) {
  next if $k eq "delete";
  $x->{$k} = $k =~ /^(interfaces|peers|allowed_ips)$/ ? $o{$k} : $o{$k}[0];
} delete $x->{$_} for @{ $o{delete} // [] };
  if (($x->{role} // "") eq "internal") { s/,public_key=[^,]*//, $_ .= ",public_key=` + keyG + `" for @{ $x->{interfaces} } } };
if ("$cmd $path" eq "create /cluster/sdn/fabrics/fabric") { die if $s->{fabrics}{$o{id}[0]}; $keep->($s->{fabrics}{$o{id}[0]} = {}) }
elsif ("$cmd $path" eq "set /cluster/sdn/fabrics/fabric/pcwan") { $keep->($s->{fabrics}{pcwan} or die) }
elsif ("$cmd $path" eq "create /cluster/sdn/fabrics/node/pcwan") { die if $s->{nodes}{$o{node_id}[0]} or not $s->{fabrics}{pcwan}; $keep->($s->{nodes}{$o{node_id}[0]} = {}) }
elsif ("$cmd $path" =~ m{^set /cluster/sdn/fabrics/node/pcwan/(.+)$}) { $keep->($s->{nodes}{$1} or die) }
elsif ("$cmd $path" =~ m{^delete /cluster/sdn/fabrics/node/pcwan/(.+)$}) { delete $s->{nodes}{$1} or die }
else { die "no fake for $cmd $path\n" }
for my $n (values %{ $s->{nodes} }) { for (@{ $n->{peers} // [] }) { /node=([^,]+)/; $s->{nodes}{$1} or die "peer $1 does not exist\n" } }
open my $f, ">", "$d/saved"; print $f $js->encode($s);
`

// gatewayNode is a node made of fake programs and a directory instead of /etc.
type gatewayNode struct {
	t   *testing.T
	dir string
}

func newGatewayNode(t *testing.T) gatewayNode {
	t.Helper()
	n := gatewayNode{t, t.TempDir()}
	for _, d := range []string{"bin", "etc/systemd/system"} {
		if err := os.MkdirAll(filepath.Join(n.dir, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// only these of the real machine: it may have a wg of its own
	for _, c := range []string{"bash", "sh", "perl", "sed", "grep", "cut", "tr", "sort", "head", "cat", "mv", "cp", "rm", "mkdir", "paste", "env", "touch"} {
		real, err := exec.LookPath(c)
		if err != nil {
			t.Skip(err)
		}
		if err := os.Symlink(real, filepath.Join(n.dir, "bin", c)); err != nil {
			t.Fatal(err)
		}
	}
	flock, err := exec.LookPath("flock")
	if err != nil {
		t.Skip(err)
	}
	for name, text := range map[string]string{
		"pvesh":      fakePvesh,
		"flock":      "echo >> $FAKE/locks; [ ! -e $FAKE/held ] && exec " + flock + ` "$@"`,
		"id":         "echo $(cat $FAKE/uid)",
		"hostname":   "cat $FAKE/host",
		"pveversion": `echo "pve-manager/$(cat $FAKE/version)/0123456789abcdef (running kernel: 7.0.2-1-pve)"`,
		"ip":         `[ "$*" = "-o link show dev pcwan" ] && [ -e $FAKE/iface ]`,
		"ss":         "cat $FAKE/ss",
		"apt-get":    `echo "apt-get $*" >> $FAKE/calls; [ "$1" = update ] && exit 100; [ -e $FAKE/lists ] || { touch $FAKE/lists; exit 1; }; printf '#!/bin/sh\ncat $FAKE/wg-$3\n' > $FAKE/bin/wg; chmod 755 $FAKE/bin/wg`,
		"nft": `case "$1 $2" in "-c -f") [ ! -e $FAKE/badrules ] ;; "-f "*) [ ! -e $FAKE/badload ] && cp "$2" $FAKE/table ;;
"list table") [ "$3 $4" = "inet proxcloud_peering" ] && if [ -e $FAKE/otherpool ]; then grep -v 10.101 $FAKE/table; else cat $FAKE/table; fi | sed 's/ ne / != /; s/^ */\t/' ;; *) exit 2 ;; esac`,
		"systemctl": `echo "systemctl $*" >> $FAKE/calls; [ "$1" = restart ] || exit 0; nft $(sed -n 's,^ExecStart=/usr/sbin/nft ,,p' $FAKE/etc/systemd/system/$2)`,
		"chmod":     "exec /bin/chmod \"$@\"",
	} {
		if !strings.HasPrefix(text, "#!") {
			text = "#!/bin/sh\n" + text + "\n"
		}
		if err := os.WriteFile(filepath.Join(n.dir, "bin", name), []byte(text), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name, text := range map[string]string{"uid": "0\n", "host": "pve1.example.test\n", "version": "9.3.1", "ss": "", "wg-listen-port": "51820\n", "wg-public-key": keyG + "\n"} {
		n.write(name, text)
	}
	return n
}

func (n gatewayNode) write(name, text string) {
	n.t.Helper()
	if err := os.WriteFile(filepath.Join(n.dir, name), []byte(text), 0o644); err != nil {
		n.t.Fatal(err)
	}
}

func (n gatewayNode) rules(rules []FirewallRule) {
	n.t.Helper()
	raw, err := json.Marshal(rules)
	if err != nil {
		n.t.Fatal(err)
	}
	n.write("rules", string(raw))
}

// later are the rules from the second read on.
func (n gatewayNode) later(rules []FirewallRule) {
	n.rules(rules)
	n.write("rules-later", n.read("rules"))
}

func (n gatewayNode) read(name string) string {
	raw, err := os.ReadFile(filepath.Join(n.dir, name))
	if err != nil && !os.IsNotExist(err) {
		n.t.Fatal(err)
	}
	return string(raw)
}

// command is the gateway command for these peers, ready to start on the node. The portal wrote their rules, unless the
// test did.
func (n gatewayNode) command(peers ...Tunnel) *exec.Cmd {
	n.t.Helper()
	if _, err := os.Stat(filepath.Join(n.dir, "rules-of-test")); err != nil {
		var rules []FirewallRule
		_ = json.Unmarshal([]byte(n.read("rules")), &rules)
		for _, p := range peers {
			rules = append(rules, tunnelRules(p)...)
		}
		n.rules(rules)
	}
	s, err := PeeringScript(PeeringSetup{Gateway: "pve1", Port: 51820, Peers: peers})
	if err != nil {
		n.t.Fatal(err)
	}
	s = strings.NewReplacer("/etc/proxcloud", n.dir+"/etc/proxcloud", "/etc/systemd/system", n.dir+"/etc/systemd/system", "/run/", n.dir+"/").Replace(s)
	cmd := exec.Command(filepath.Join(n.dir, "bin", "bash"), "-c", s)
	cmd.Env = []string{"FAKE=" + n.dir, "PATH=" + filepath.Join(n.dir, "bin")}
	return cmd
}

// run answers the output, the exit code and what was written to Proxmox.
func (n gatewayNode) run(peers ...Tunnel) (out string, exit int, writes []string) {
	n.t.Helper()
	cmd := n.command(peers...)
	n.write("writes", "")
	n.write("calls", "")
	raw, _ := cmd.CombinedOutput()
	return string(raw), cmd.ProcessState.ExitCode(), strings.Split(strings.TrimSpace(n.read("writes")), "\n")
}

func TestPeeringScript(t *testing.T) {
	n := newGatewayNode(t)
	locA, locB := PeerNodeName("site-a"), PeerNodeName("site-b")
	const api, iface = "/cluster/sdn/fabrics", " --protocol wireguard --interfaces name=pcwan,listen_port=51820,mtu=1420"
	peer := func(ids ...string) (s string) {
		for _, id := range slices.Sorted(slices.Values(ids)) {
			s += " --peers type=external,node=" + id + ",iface=pcwan"
		}
		return s
	}
	noKey, moved := siteA, siteA
	noKey.RemoteKey, moved.RemotePort = "", 40000
	for _, step := range []struct {
		name  string
		peers []Tunnel
		want  []string
		pools []string
		out   string
	}{
		{"first run", []Tunnel{noKey}, []string{"create " + api + "/fabric --id pcwan --protocol wireguard --persistent_keepalive 25",
			"create " + api + "/node/pcwan --node_id pve1 --protocol wireguard --role internal --interfaces name=pcwan,listen_port=51820,mtu=1420"}, []string{siteA.RemotePool}, "1 of the other locations have no key"},
		{"the peer has a key", []Tunnel{siteA}, []string{"create " + api + "/node/pcwan --node_id " + locA + " --protocol wireguard --role external --public_key " + keyA + " --endpoint 203.0.113.20:51821 --allowed_ips 10.101.0.0/16",
			"set " + api + "/node/pcwan/pve1" + iface + peer(locA)}, []string{siteA.RemotePool}, ""},
		{"repeated", []Tunnel{siteA}, []string{""}, []string{siteA.RemotePool}, ""},
		{"a third location", []Tunnel{siteA, siteB}, []string{"create " + api + "/node/pcwan --node_id " + locB + " --protocol wireguard --role external --public_key " + keyB + " --endpoint 198.51.100.30:51820 --allowed_ips 10.102.0.0/16",
			"set " + api + "/node/pcwan/pve1" + iface + peer(locA, locB)}, []string{siteA.RemotePool, siteB.RemotePool}, ""},
		{"repeated in another order", []Tunnel{siteB, siteA}, []string{""}, []string{siteA.RemotePool, siteB.RemotePool}, ""},
		{"a key that cannot be read now", []Tunnel{noKey, siteB}, []string{""}, []string{siteA.RemotePool, siteB.RemotePool}, ""},
		{"another port there", []Tunnel{moved, siteB}, []string{"set " + api + "/node/pcwan/" + locA + " --protocol wireguard --public_key " + keyA + " --endpoint 203.0.113.20:40000 --allowed_ips 10.101.0.0/16"}, []string{siteA.RemotePool, siteB.RemotePool}, ""},
		{"a location removed", []Tunnel{siteB}, []string{"set " + api + "/node/pcwan/pve1" + iface + peer(locB), "delete " + api + "/node/pcwan/" + locA}, []string{siteA.RemotePool, siteB.RemotePool}, ""},
		{"nothing has the removed range any more", []Tunnel{siteB}, []string{""}, []string{siteB.RemotePool}, ""},
		{"the last one removed", nil, []string{"set " + api + "/node/pcwan/pve1" + iface + " --delete peers", "delete " + api + "/node/pcwan/" + locB}, []string{siteB.RemotePool}, ""},
		{"none left", nil, []string{""}, nil, ""},
	} {
		out, exit, writes := n.run(step.peers...)
		if exit != 0 || !slices.Equal(writes, step.want) {
			t.Fatalf("%s: exit %d\n%s\nwrites %q\nwant   %q", step.name, exit, out, writes, step.want)
		}
		if !strings.Contains(out, keyG+"\n") || !strings.HasSuffix(out, "\nNow press Apply in the portal.\n") || !strings.Contains(out, step.out) || (step.out == "") == strings.Contains(out, "no key") {
			t.Errorf("%s: %s", step.name, out)
		}
		if calls := n.read("calls"); !strings.Contains(calls, "systemctl daemon-reload\nsystemctl enable proxcloud-peering.service\nsystemctl restart proxcloud-peering.service\n") {
			t.Errorf("%s: calls %s", step.name, calls)
		}
		for _, p := range []string{siteA.RemotePool, siteB.RemotePool} {
			if got := strings.Count(n.read("table"), p); got != 2 && slices.Contains(step.pools, p) || got != 0 && !slices.Contains(step.pools, p) {
				t.Errorf("%s: the guard has %s %d times:\n%s", step.name, p, got, n.read("table"))
			}
		}
	}
	// A list that somebody changed by hand comes back.
	n.write("saved", strings.Replace(strings.Replace(n.read("saved"), "mtu=1420", "mtu=1500", 1), `"25"`, `"0"`, 1))
	if out, exit, writes := n.run(); exit != 0 || len(writes) != 2 {
		t.Errorf("changed by hand: exit %d, writes %q\n%s", exit, writes, out)
	}
	if out, exit, _ := n.run(siteA); exit != 0 {
		t.Fatal(out)
	}
	n.write("saved", strings.Replace(n.read("saved"), "iface=pcwan", "iface=pcwan,skip_route_generation=1", 1))
	if out, exit, writes := n.run(siteA); exit != 0 || !slices.Equal(writes, []string{"set " + api + "/node/pcwan/pve1" + iface + peer(locA)}) {
		t.Errorf("a peer without a route: exit %d, writes %q\n%s", exit, writes, out)
	}
	unit := n.read("etc/systemd/system/proxcloud-peering.service")
	for _, want := range []string{"\nDefaultDependencies=no\n", "\nAfter=local-fs.target nftables.service\n", "\nBefore=network-pre.target\n", "\nWants=network-pre.target\n",
		"\nType=oneshot\n", "\nRemainAfterExit=yes\n", "\nWantedBy=sysinit.target\n"} {
		if !strings.Contains(unit, want) {
			t.Errorf("no %q in\n%s", want, unit)
		}
	}
	if strings.Contains(unit, "RequiredBy") {
		t.Errorf("the unit can hold the network back:\n%s", unit)
	}
}

// Whatever is wrong, nothing is written to Proxmox, and what can be seen before the first write changes nothing at all.
func TestPeeringScriptStops(t *testing.T) {
	fabric := func(protocol, nodes string) string {
		return fmt.Sprintf(`{"fabrics":{"pcwan":{"id":"pcwan","protocol":%q,"persistent_keepalive":25}},"nodes":{%s}}`, protocol, nodes)
	}
	const pve2 = `"pve2":{"node_id":"pve2","role":"internal","interfaces":["name=pcwan,listen_port=1"]}`
	addressed := func(ip string) string {
		return fabric("wireguard", `"pve1":{"node_id":"pve1","role":"internal","interfaces":["name=pcwan,listen_port=51820,mtu=1420,public_key=`+keyG+`,`+ip+`"]}`)
	}
	for name, tc := range map[string]struct {
		files map[string]string
		out   string
		late  bool // after the guard was written
	}{
		"not root":                      {files: map[string]string{"uid": "1000"}, out: "root shell"},
		"wrong node":                    {files: map[string]string{"host": "pve10"}, out: "this is the node pve10"},
		"old version":                   {files: map[string]string{"version": "9.2.14"}, out: "needs 9.3"},
		"another run does not end":      {files: map[string]string{"held": ""}, out: "another run of this command"},
		"no answer":                     {files: map[string]string{"unreadable": ""}, out: "could not be read"},
		"another node in the fabric":    {files: map[string]string{"saved": fabric("wireguard", pve2)}, out: "the node pve2"},
		"another node, running only":    {files: map[string]string{"running": fabric("wireguard", pve2)}, out: "the node pve2"},
		"an external node of somebody":  {files: map[string]string{"saved": fabric("wireguard", `"loc1":{"node_id":"loc1","role":"external","public_key":"x","endpoint":"y"}`)}, out: "the node loc1"},
		"another interface":             {files: map[string]string{"saved": fabric("wireguard", `"pve1":{"node_id":"pve1","role":"internal","interfaces":["name=wg7,listen_port=1"]}`)}, out: "the interface wg7"},
		"an address of the interface":   {files: map[string]string{"saved": addressed("ip=192.0.2.1/32")}, out: "the setting ip of the interface pcwan"},
		"an IPv6 address, running only": {files: map[string]string{"running": addressed("ip6=2001:db8::1/128")}, out: "the setting ip6 of the interface pcwan"},
		"a range of everything":         {files: map[string]string{"running": fabric("wireguard", `"loc0123456789ab":{"node_id":"loc0123456789ab","role":"external","allowed_ips":["0.0.0.0/0"]}`)}, out: "the network range 0.0.0.0/0"},
		"a range with host bits":        {files: map[string]string{"saved": fabric("wireguard", `"loc0123456789ab":{"node_id":"loc0123456789ab","role":"external","allowed_ips":["10.101.3.4/16"]}`)}, out: "the network range 10.101.3.4/16"},
		"another type":                  {files: map[string]string{"saved": fabric("ospf", "")}, out: "the type ospf"},
		"an interface of somebody":      {files: map[string]string{"iface": ""}, out: "has an interface pcwan already"},
		"a fabric without a gateway":    {files: map[string]string{"iface": "", "running": fabric("wireguard", "")}, out: "has an interface pcwan already"},
		"the port is taken":             {files: map[string]string{"ss": "UNCONN 0 0 0.0.0.0:51820 0.0.0.0:*"}, out: "UDP port 51820 is used"},
		"rules refused":                 {files: map[string]string{"badrules": ""}, out: "does not take the rules", late: true},
		"guard does not load":           {files: map[string]string{"badload": ""}, out: "the guard did not load", late: true},
		"guard without the range":       {files: map[string]string{"otherpool": ""}, out: "the guard does not hold 10.101.0.0/16", late: true},
	} {
		t.Run(name, func(t *testing.T) {
			n := newGatewayNode(t)
			for f, text := range tc.files {
				n.write(f, text)
			}
			out, exit, writes := n.run(siteA)
			if exit != 1 || !strings.Contains(out, tc.out) || !slices.Equal(writes, []string{""}) {
				t.Errorf("exit %d, writes %q\n%s", exit, writes, out)
			}
			if nothing := n.read("calls") == "" && n.read("etc/proxcloud/peering.nft") == ""; !tc.late && !nothing || tc.late == strings.Contains(out, "Nothing was changed") {
				t.Errorf("calls %q\n%s", n.read("calls"), out)
			}
		})
	}
	// A command that was made before the gateway was taken away: its rules are gone, or do less than they say.
	t.Run("without the rules that close the tunnel", func(t *testing.T) {
		for name, change := range map[string]func([]FirewallRule) []FirewallRule{
			"none":               func([]FirewallRule) []FirewallRule { return []FirewallRule{} },
			"one way":            func(r []FirewallRule) []FirewallRule { return slices.Delete(r, 2, 3) },
			"disabled":           func(r []FirewallRule) []FirewallRule { r[1].Enable = 0; return r },
			"for one protocol":   func(r []FirewallRule) []FirewallRule { r[1].Proto = "tcp"; return r },
			"on one interface":   func(r []FirewallRule) []FirewallRule { r[2].Iface = "vmbr0"; return r },
			"to one destination": func(r []FirewallRule) []FirewallRule { r[1].Dest = "10.100.0.0/16"; return r },
		} {
			n := newGatewayNode(t)
			n.write("rules-of-test", "")
			n.rules(change(tunnelRules(siteA)))
			if out, exit, writes := n.run(siteA); exit != 1 || !slices.Equal(writes, []string{""}) || !strings.Contains(out, "does not have the rules that close the tunnel") ||
				!strings.Contains(out, "Nothing was changed") || n.read("calls") != "" {
				t.Errorf("%s: exit %d, writes %q\n%s", name, exit, writes, out)
			}
		}
	})
	t.Run("the rules go while it writes", func(t *testing.T) {
		n := newGatewayNode(t)
		n.write("removal", "")
		out, exit, _ := n.run(siteA)
		if exit != 1 || !strings.Contains(out, "went away meanwhile") || strings.Contains(n.read("saved"), "node="+PeerNodeName("site-a")) {
			t.Errorf("exit %d, saved %s\n%s", exit, n.read("saved"), out)
		}
	})
	// The second look at the rules, after the locations were saved and before the gateway names them.
	t.Run("the second look", func(t *testing.T) {
		named := func(n gatewayNode, site string) bool {
			return strings.Contains(n.read("saved"), "node="+PeerNodeName(site))
		}
		both := append(tunnelRules(siteA), tunnelRules(siteB)...)
		for name, tc := range map[string]struct {
			later func(n gatewayNode)
			out   string
			a, b  bool // named as a peer afterwards, where a worked before
		}{
			"cannot be read": {func(n gatewayNode) { n.write("unreadable-later", "") }, "could not be read again", true, false},
			"is no list":     {func(n gatewayNode) { n.write("rules-later", `[{"type":`) }, "could not be read again", true, false},
			"a DROP of the new one is missing": {func(n gatewayNode) { n.later(slices.Delete(slices.Clone(both), 6, 7)) },
				"no peers in the saved tunnel: " + PeerNodeName("site-b"), true, false},
			"the ACCEPT of the new one is missing": {func(n gatewayNode) { n.later(slices.Delete(slices.Clone(both), 4, 5)) },
				"no peers in the saved tunnel: " + PeerNodeName("site-b"), true, false},
			"a DROP of the working one is missing": {func(n gatewayNode) { n.later(slices.Delete(slices.Clone(both), 1, 2)) },
				"no peers in the saved tunnel: " + PeerNodeName("site-a"), false, true},
			"the ACCEPT of the working one is missing": {func(n gatewayNode) { n.later(slices.Delete(slices.Clone(both), 0, 1)) }, "", true, true},
		} {
			n := newGatewayNode(t)
			if out, exit, _ := n.run(siteA); exit != 0 {
				t.Fatal(out)
			}
			tc.later(n)
			out, exit, _ := n.run(siteA, siteB)
			if (exit == 0) != (tc.out == "") || !strings.Contains(out, tc.out) || named(n, "site-a") != tc.a || named(n, "site-b") != tc.b {
				t.Errorf("%s: exit %d, saved %s\n%s", name, exit, n.read("saved"), out)
			}
		}
		n := newGatewayNode(t)
		if out, exit, _ := n.run(siteA); exit != 0 {
			t.Fatal(out)
		}
		n.write("unreadable-later", "")
		if out, exit, writes := n.run(siteA); exit != 1 || !slices.Equal(writes, []string{""}) || !named(n, "site-a") {
			t.Errorf("an unchanged command: exit %d, writes %q\n%s", exit, writes, out)
		}
	})
	t.Run("a changed range is no peer until its rules were looked for", func(t *testing.T) {
		n := newGatewayNode(t)
		if out, exit, _ := n.run(siteA, siteB); exit != 0 {
			t.Fatal(out)
		}
		moved, a, b := siteB, PeerNodeName("site-a"), PeerNodeName("site-b")
		moved.RemotePool = "10.103.0.0/16"
		const set, peer = "set /cluster/sdn/fabrics/node/pcwan/", " --peers type=external,node="
		gateway := set + "pve1 --protocol wireguard --interfaces name=pcwan,listen_port=51820,mtu=1420"
		peers := []string{a, b}
		slices.Sort(peers)
		out, exit, writes := n.run(siteA, moved)
		if exit != 0 || !slices.Equal(writes, []string{gateway + peer + a + ",iface=pcwan",
			set + b + " --protocol wireguard --public_key " + keyB + " --endpoint 198.51.100.30:51820 --allowed_ips 10.103.0.0/16",
			gateway + peer + peers[0] + ",iface=pcwan" + peer + peers[1] + ",iface=pcwan"}) {
			t.Errorf("exit %d, writes %q\n%s", exit, writes, out)
		}
	})
	t.Run("a long list of rules", func(t *testing.T) {
		n := newGatewayNode(t)
		var rules []FirewallRule
		for i := range 2000 {
			rules = append(rules, peering(fmt.Sprintf("project-%d", i), "10.100.1.0/24", "10.100.2.0/24"))
		}
		n.rules(rules)
		if out, exit, _ := n.run(siteA); exit != 0 || len(n.read("rules")) < 256<<10 {
			t.Errorf("exit %d with %d bytes of rules\n%s", exit, len(n.read("rules")), out)
		}
	})
	t.Run("the port is our own", func(t *testing.T) {
		n := newGatewayNode(t)
		if out, exit, _ := n.run(siteA); exit != 0 {
			t.Fatal(out)
		}
		n.write("running", n.read("saved"))
		n.write("iface", "")
		n.write("ss", "UNCONN 0 0 0.0.0.0:51820 0.0.0.0:*")
		if out, exit, writes := n.run(siteA); exit != 0 || !slices.Equal(writes, []string{""}) {
			t.Errorf("exit %d, writes %q\n%s", exit, writes, out)
		}
	})
	t.Run("the interface has another key", func(t *testing.T) {
		n := newGatewayNode(t)
		if out, exit, _ := n.run(siteA); exit != 0 {
			t.Fatal(out)
		}
		n.write("running", n.read("saved"))
		n.write("iface", "")
		n.write("wg-public-key", keyB+"\n")
		guard := n.read("etc/proxcloud/peering.nft")
		if out, exit, writes := n.run(siteB); exit != 1 || !slices.Equal(writes, []string{""}) || !strings.Contains(out, "does not have the key of the applied fabric") ||
			!strings.Contains(out, "Nothing was changed") || n.read("calls") != "" || n.read("etc/proxcloud/peering.nft") != guard {
			t.Errorf("exit %d, writes %q\n%s", exit, writes, out)
		}
	})
	// A location that was taken away is connected until the apply, also when Proxmox refuses the change or its range moved.
	t.Run("the range of a running peer stays in the guard", func(t *testing.T) {
		n := newGatewayNode(t)
		if out, exit, _ := n.run(siteA, siteB); exit != 0 {
			t.Fatal(out)
		}
		n.write("running", n.read("saved"))
		n.write("iface", "")
		moved := siteB
		moved.RemotePool = "10.103.0.0/16"
		held := func(what string, pools ...string) {
			t.Helper()
			for _, p := range []string{siteA.RemotePool, siteB.RemotePool, moved.RemotePool} {
				if got := strings.Count(n.read("table"), p); got != 2 && slices.Contains(pools, p) || got != 0 && !slices.Contains(pools, p) {
					t.Errorf("%s: the guard has %s %d times:\n%s", what, p, got, n.read("table"))
				}
			}
		}
		n.write("refuse", "")
		if out, exit, _ := n.run(moved); exit != 1 {
			t.Fatal(out)
		}
		held("refused", siteA.RemotePool, siteB.RemotePool, moved.RemotePool)
		if err := os.Remove(filepath.Join(n.dir, "refuse")); err != nil {
			t.Fatal(err)
		}
		for _, what := range []string{"saved", "repeated before the apply"} {
			if out, exit, _ := n.run(moved); exit != 0 || !strings.Contains(out, "also keeps 10.101.0.0/16 10.102.0.0/16,") {
				t.Fatalf("%s: exit %d\n%s", what, exit, out)
			}
			held(what, siteA.RemotePool, siteB.RemotePool, moved.RemotePool)
		}
		n.write("running", n.read("saved"))
		if out, exit, writes := n.run(moved); exit != 0 || !slices.Equal(writes, []string{""}) || strings.Contains(out, "also keeps") {
			t.Errorf("exit %d, writes %q\n%s", exit, writes, out)
		}
		held("applied", moved.RemotePool)
	})
	t.Run("Proxmox refuses", func(t *testing.T) {
		n := newGatewayNode(t)
		n.write("refuse", "")
		if out, exit, writes := n.run(siteA); exit != 1 || len(writes) != 1 || strings.Contains(out, "press Apply in") || !strings.Contains(out, "Do not press Apply") {
			t.Errorf("exit %d, writes %q\n%s", exit, writes, out)
		}
	})
}

// Two commands with different peers at one time, as the portal's lock covers neither: the second one waits, and no peer that
// the first one is about to save is ever without the guard.
func TestPeeringScriptOverlapping(t *testing.T) {
	n := newGatewayNode(t)
	if out, exit, _ := n.run(siteA); exit != 0 {
		t.Fatal(out)
	}
	n.write("locks", "")
	n.write("pause", "")
	type result struct {
		out string
		err error
	}
	start := func(peers ...Tunnel) chan result {
		cmd, done := n.command(peers...), make(chan result, 1)
		go func() {
			raw, err := cmd.CombinedOutput()
			done <- result{string(raw), err}
		}()
		return done
	}
	until := func(what string, ok func() bool, ended chan result) {
		t.Helper()
		for end := time.Now().Add(30 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
			select {
			case r := <-ended:
				t.Fatalf("%s: a command ended before: %v\n%s\nthe guard:\n%s", what, r.err, r.out, n.read("table"))
			default:
			}
			if time.Now().After(end) {
				t.Fatalf("%s: not in 30 seconds", what)
			}
		}
	}
	defer os.Remove(filepath.Join(n.dir, "pause"))
	both := start(siteA, siteB)
	until("the first is about to save the new peer", func() bool { _, err := os.Stat(filepath.Join(n.dir, "paused")); return err == nil }, both)
	one := start(siteA)
	until("the second asks for the lock", func() bool { return n.read("locks") == "\n\n" }, one)
	select {
	case r := <-one:
		t.Fatalf("the second did not wait: %v\n%s", r.err, r.out)
	case <-time.After(300 * time.Millisecond):
	}
	if got := strings.Count(n.read("table"), siteB.RemotePool); got != 2 {
		t.Errorf("the guard has the new range %d times:\n%s", got, n.read("table"))
	}
	if err := os.Remove(filepath.Join(n.dir, "pause")); err != nil {
		t.Fatal(err)
	}
	if r := <-both; r.err != nil {
		t.Errorf("the first: %v\n%s", r.err, r.out)
	}
	// It read the fabric after the first had saved the new peer: it takes the peer away and keeps the range until the apply.
	if r := <-one; r.err != nil || !strings.Contains(r.out, "also keeps "+siteB.RemotePool+",") {
		t.Errorf("the second: %v\n%s", r.err, r.out)
	}
	if strings.Contains(n.read("saved"), PeerNodeName("site-b")) || strings.Count(n.read("table"), siteB.RemotePool) != 2 {
		t.Errorf("saved %s\nthe guard:\n%s", n.read("saved"), n.read("table"))
	}
}

func TestPeeringScriptIsSafeToPaste(t *testing.T) {
	s, err := PeeringScript(PeeringSetup{Gateway: "pve-1", Port: 51820, Peers: []Tunnel{siteA, siteB}})
	if err != nil {
		t.Fatal(err)
	}
	for i, l := range strings.Split(s, "\n") {
		if strings.Contains(l, "\t") || bangOutsideSingleQuotes(l) || regexp.MustCompile(`@[A-Z]+@`).MatchString(l) {
			t.Errorf("line %d: %q", i+1, l)
		}
	}
	if regexp.MustCompile(`(?i)private|/etc/pve/`).MatchString(s) {
		t.Error("the command touches a private key")
	}
	_, inner, _ := strings.Cut(s, "<<'NODE_PEERING'\n")
	inner, _, _ = strings.Cut(inner, "\nNODE_PEERING\n")
	for _, script := range []string{s, inner} {
		if out, err := exec.Command("bash", "-n", "-c", script).CombinedOutput(); err != nil {
			t.Errorf("bash -n: %v %s", err, out)
		}
	}
	dir := t.TempDir()
	if _, err := exec.LookPath("shellcheck"); err == nil {
		file := filepath.Join(dir, "inner.sh")
		if err := os.WriteFile(file, []byte(inner), 0o600); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("shellcheck", "-s", "bash", "-S", "warning", file).CombinedOutput(); err != nil {
			t.Errorf("shellcheck: %s", out)
		}
	}
	if _, err := exec.LookPath("nft"); err == nil {
		n := newGatewayNode(t)
		if out, exit, _ := n.run(siteA, siteB); exit != 0 {
			t.Fatal(out)
		}
		file := filepath.Join(n.dir, "etc/proxcloud/peering.nft")
		// nft asks the kernel also for a check, which takes root
		if out, err := exec.Command("nft", "-c", "-f", file).CombinedOutput(); err != nil && !strings.Contains(string(out), "Operation not permitted") {
			t.Errorf("nft: %s", out)
		}
	}

	for _, node := range []string{"", "x'; id; '", "$(id)", "a b", "a\nid", "-i", "../x", "pve1.example.test", PeerNodeName("site-a")} {
		if _, err := PeeringScript(PeeringSetup{Gateway: node, Port: 51820}); err == nil {
			t.Errorf("node %q accepted", node)
		}
	}
	otherPort, noPort, twin := siteA, siteA, siteA
	otherPort.Port, noPort.RemotePort, twin.RemoteKey = 51821, 0, keyB
	for name, setup := range map[string]PeeringSetup{
		"port 0": {Gateway: "pve1"}, "port 65536": {Gateway: "pve1", Port: 65536},
		"rules for another port": {Gateway: "pve1", Port: 51820, Peers: []Tunnel{otherPort}},
		"no port there":          {Gateway: "pve1", Port: 51820, Peers: []Tunnel{noPort}},
		"one key twice":          {Gateway: "pve1", Port: 51820, Peers: []Tunnel{twin, siteB}},
	} {
		if _, err := PeeringScript(setup); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}
