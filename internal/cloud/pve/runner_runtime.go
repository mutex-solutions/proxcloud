package pve

import (
	"cmp"
	"context"
	"encoding/base64"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"
)

// RunnerAttachment is a site-owned reservation, never project request input.
// Store only non-secret, comparable fields; the opaque Lease belongs to a slot,
// cluster and clone generation. The site's allocator must implement owner-CAS release.
type RunnerAttachment struct {
	Slot, Cluster, UUID, Lease       string
	CIDR, IP, Gateway, Resolver, MAC string
	// Comma-separated additional IPv4 management, service and site-public prefixes.
	// Completeness is established by the qualified site; an empty list is never accepted.
	Deny string
	// Project and VNet name the project network of a pool that asked for one; empty means RunnerVNet. Subnets are that
	// network's and Open are the project's, both comma-separated and as they were when the slot got its lease.
	Project, VNet, Subnets, Open string
	// DHCP: that network's own server assigns the address, so IP is empty.
	DHCP bool
}

const RunnerVNet = "pcrunnet"
const RunnerZone = "pcrunzon"

var runnerDeny = []string{"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12", "192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "192.168.0.0/16", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "224.0.0.0/4", "240.0.0.0/4"}

func runnerSubnet(cidr, gateway string) (netip.Prefix, netip.Addr, bool) {
	p, err := netip.ParsePrefix(cidr)
	gw, gwErr := netip.ParseAddr(gateway)
	return p, gw, err == nil && gwErr == nil && p.Addr().Is4() && p == p.Masked() && p.Addr().IsPrivate() &&
		p.Bits() >= 16 && p.Bits() <= 30 && p.Contains(gw) && gw != p.Addr() && p.Contains(gw.Next())
}

func (a RunnerAttachment) Valid(slot, cluster, uuid string) bool {
	if slot == "" || cluster == "" || uuid == "" || a.Slot != slot || a.Cluster != cluster || a.UUID != uuid || a.Lease == "" || len(a.Lease) > 128 || a.Deny == "" || len(a.Deny) > 4096 {
		return false
	}
	s, gw, ok := runnerSubnet(a.CIDR, a.Gateway)
	ip, e1 := netip.ParseAddr(a.IP)
	dns, e3 := netip.ParseAddr(a.Resolver)
	mac, e4 := net.ParseMAC(a.MAC)
	if !ok || !a.projectNetworkValid() || e3 != nil || e4 != nil || !dns.Is4() || !dns.IsGlobalUnicast() || len(mac) != 6 || mac[0]&3 != 2 {
		return false
	}
	if !a.DHCP && (e1 != nil || !ip.Is4() || !s.Contains(ip) || ip == gw || ip == s.Addr() || !s.Contains(ip.Next())) {
		return false
	}
	for _, x := range append(slices.Clone(runnerDeny), strings.Split(a.Deny, ",")...) {
		prefix, err := netip.ParsePrefix(x)
		if err != nil || !prefix.Addr().Is4() || prefix.Masked() != prefix || !a.DHCP && prefix.Contains(dns) {
			return false
		}
	}
	return true
}

func (a RunnerAttachment) rules() []FirewallRule {
	var out []FirewallRule
	add := func(act, dest, proto, port string) {
		out = append(out, FirewallRule{Type: "out", Action: act, Dest: dest, Proto: proto, DPort: port, Enable: 1, Comment: "proxcloud:runner-egress"})
	}
	add("DROP", "::/0", "", "")
	if a.Open != "" { // first match wins: the project's own networks lie inside the ranges below
		for _, x := range strings.Split(a.Open, ",") {
			add("ACCEPT", x, "", "")
		}
	}
	for _, x := range append(slices.Clone(runnerDeny), strings.Split(a.Deny, ",")...) {
		add("DROP", x, "", "")
	}
	add("DROP", "0.0.0.0/0", "tcp", "25")
	add("ACCEPT", "0.0.0.0/0", "", "")
	return out
}

func runnerRuleMatches(got, want FirewallRule, i int) bool {
	got.Digest = ""
	want.Pos = i
	return got == want
}
func (a RunnerAttachment) firewallOptions() map[string]string {
	o := map[string]string{"enable": "1", "policy_in": "DROP", "policy_out": "DROP", "ipfilter": "1", "macfilter": "1", "dhcp": "0", "ndp": "0", "radv": "0"}
	if a.DHCP {
		o["dhcp"] = "1"
	}
	return o
}

func runnerFenceOptions(o map[string]any, want map[string]string) bool {
	for k, v := range want {
		if fmt.Sprint(o[k]) != v {
			return false
		}
	}
	return true
}
func (c *Client) runnerTopology(ctx context.Context, a RunnerAttachment, node string) error {
	if a.VNet != "" {
		n, err := c.RunnerNetwork(ctx, a.Project, a.VNet, a.CIDR, node)
		if err != nil {
			return err
		}
		if n.DHCP != a.DHCP || n.Gateway != a.Gateway {
			return ErrRunnerVMIdentity
		}
	} else if err := c.runnerIsolatedTopology(ctx, a, node); err != nil {
		return err
	}
	why, warn, err := c.FirewallNotEnforcing(ctx)
	if err != nil || why != "" || warn != "" {
		return ErrRunnerVMIdentity
	}
	return nil
}

func (c *Client) runnerIsolatedTopology(ctx context.Context, a RunnerAttachment, node string) error {
	z, err := c.ListSDNZones(ctx)
	if err != nil {
		return err
	}
	found := false
	for _, v := range z {
		if v.Zone == RunnerZone {
			if found || !validRunnerZone(v) || v.State != "" || v.Pending != nil || !slices.Contains(ParseNodeList(v.Nodes), node) {
				return ErrRunnerVMIdentity
			}
			found = true
		}
	}
	if !found {
		return ErrRunnerVMIdentity
	}
	v, err := c.GetSDNVnet(ctx, RunnerVNet)
	if err != nil {
		return err
	}
	if v == nil || v.Vnet != RunnerVNet || v.Zone != RunnerZone || v.VlanAware != 0 || v.Tag != 0 || v.Pending != nil || v.State != "" {
		return ErrRunnerVMIdentity
	}
	subs, err := c.ListSDNSubnets(ctx, RunnerVNet)
	if err != nil {
		return err
	}
	if len(subs) != 1 {
		return ErrRunnerVMIdentity
	}
	sub := subs[0]
	if sub.CIDR != a.CIDR || sub.Gateway != a.Gateway || sub.SNAT != 1 || sub.Pending != nil || sub.State != "" || len(sub.DHCPRange) != 0 {
		return ErrRunnerVMIdentity
	}
	return nil
}

func runnerNIC(a RunnerAttachment) string {
	return "virtio=" + strings.ToUpper(a.MAC) + ",bridge=" + cmp.Or(a.VNet, RunnerVNet) + ",firewall=1"
}
func runnerIP(a RunnerAttachment) string {
	if a.DHCP {
		return "ip=dhcp"
	}
	_, bits, _ := strings.Cut(a.CIDR, "/")
	return "ip=" + a.IP + "/" + bits + ",gw=" + a.Gateway
}
func sameComponents(value, want string) bool {
	a, b := strings.Split(value, ","), strings.Split(want, ",")
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

// RunnerBootProfile checks exact inherited hardware, then (if attached) only
// the single assigned NIC, generated cloud-init drive and fixed boot contract.
type RunnerBootProfile struct {
	Identity          RunnerVMIdentity
	Slot, Tag         string
	CPU, Memory, Disk int
	Version           string
	Attachment        RunnerAttachment
	Deadline          time.Time
}

func (p RunnerBootProfile) config(cfg VMConfig, attached bool) bool {
	a := p.Attachment
	w := p.Identity
	if !a.Valid(p.Slot, w.Cluster, w.UUID) || !runnerPoolTag.MatchString(p.Tag) || p.CPU < 1 || p.Memory < 1 || p.Disk < 1 || p.Disk > 1<<20 || w.TemplateID <= 0 || p.Version == "" || cfg.Str("digest") == "" || cfg.Str("tags") != p.Tag || cfg.Int("cores") != p.CPU || cfg.Int("sockets") != 1 || cfg.Int("memory") != p.Memory || cfg.Str("balloon") != "0" || cfg.Str("onboot") != "0" || cfg.Str("ciupgrade") != "0" || cfg.Str("boot") != "order=scsi0" {
		return false
	}
	root, ok := runnerRoot(cfg, w.Store, w.VMID, w.TemplateID, false)
	if !ok || root != int64(p.Disk)<<30 {
		return false
	}
	if !strings.HasPrefix(cfg.Str("ide2"), w.Store+":vm-"+strconv.Itoa(w.VMID)+"-cloudinit,") || !strings.Contains(","+cfg.Str("ide2")+",", ",media=cdrom,") {
		return false
	}
	isolated := make(VMConfig, len(cfg))
	for k, v := range cfg {
		if attached && (k == "net0" || k == "ipconfig0") {
			continue
		}
		isolated[k] = v
	}
	if !runnerIsolatedConfig(isolated) {
		return false
	}
	if !attached {
		return true
	}
	return sameComponents(strings.ToLower(cfg.Str("net0")), strings.ToLower(runnerNIC(a))) && sameComponents(cfg.Str("ipconfig0"), runnerIP(a)) && cfg.Str("nameserver") == a.Resolver
}

func (c *Client) runnerVMFence(ctx context.Context, p RunnerBootProfile) error {
	w, a := p.Identity, p.Attachment
	o, e := c.GetVMFirewallOptions(ctx, w.Node, w.VMID)
	if e != nil || !runnerFenceOptions(o, a.firewallOptions()) {
		return &RunnerCheckError{"the VM's firewall options"}
	}
	entries, e := c.ListVMIPSetEntries(ctx, w.Node, w.VMID, "ipfilter-net0")
	if e != nil {
		return &RunnerCheckError{"the VM's address filter"}
	}
	if missing, ok := a.missingFilter(entries); !ok || len(missing) != 0 {
		return &RunnerCheckError{"the VM's address filter"}
	}
	rules, e := c.ListVMFirewallRules(ctx, w.Node, w.VMID)
	want := a.rules()
	if e != nil || len(rules) != len(want) {
		return &RunnerCheckError{"the VM's firewall rules"}
	}
	for i, r := range rules {
		if !runnerRuleMatches(r, want[i], i) {
			return &RunnerCheckError{"the VM's firewall rules"}
		}
	}
	return nil
}

// CheckRunnerBoot never uses QGA. Site qualification is independent of this readback.
func (c *Client) CheckRunnerBoot(ctx context.Context, p RunnerBootProfile) (RunnerObservation, error) {
	w := p.Identity
	ob, cfg, err := c.runnerConfigOf(ctx, w)
	if err != nil || ob.Absent || w.UUID == "" || ob.UUID != w.UUID || !p.config(cfg, true) {
		return ob, &RunnerCheckError{"the VM's identity, hardware or network card"}
	}
	if !runnerTimerValid(cfg, p.Deadline, time.Now(), ob.Stopped) {
		return ob, &RunnerCheckError{"the VM's power-off timer"}
	}
	if !ob.Stopped {
		live, err := c.GetVMConfigCurrent(ctx, w.Node, w.VMID)
		if err != nil || vmConfigUUID(live) != w.UUID || !p.config(live, true) || live.Str("smbios1") != cfg.Str("smbios1") {
			return ob, &RunnerCheckError{"the running VM's hardware or network card"}
		}
	}
	if err = c.RunnerSource(ctx, w.Node, w.TemplateID, p.Version, w.Store, p.Disk); err != nil {
		return ob, &RunnerCheckError{"the runner template or its store"}
	}
	if err = c.runnerTopology(ctx, p.Attachment, w.Node); err != nil {
		return ob, &RunnerCheckError{"the runner network or the cluster firewall"}
	}
	return ob, c.runnerVMFence(ctx, p)
}

func runnerTimerValid(cfg VMConfig, deadline, now time.Time, stopped bool) bool {
	var encoded, serial string
	for _, field := range strings.Split(cfg.Str("smbios1"), ",") {
		k, v, _ := strings.Cut(field, "=")
		switch k {
		case "base64":
			if encoded != "" {
				return false
			}
			encoded = v
		case "serial":
			if serial != "" {
				return false
			}
			serial = v
		}
	}
	raw, e := base64.StdEncoding.DecodeString(serial)
	v, ok := strings.CutPrefix(string(raw), "pc-runner-life-")
	m, e2 := strconv.Atoi(v)
	return e == nil && e2 == nil && encoded == "1" && ok && strconv.Itoa(m) == v && m > 0 && m <= 7530 && now.Before(deadline) && (!stopped || time.Duration(m)*time.Minute <= deadline.Sub(now))
}

// Detach the recorded NIC only after the exact runtime guest has stopped. A
// mismatching attachment is retained, not overwritten or destroyed by number.
func (c *Client) DetachRunnerBoot(ctx context.Context, p RunnerBootProfile, fence func() error) error {
	w := p.Identity
	ob, cfg, e := c.runnerConfigOf(ctx, w)
	if e != nil || w.UUID == "" || ob.UUID != w.UUID || !ob.Stopped || !p.config(cfg, true) {
		return ErrRunnerVMIdentity
	}
	if e = fence(); e != nil {
		return e
	}
	up, e := c.SetVMConfig(ctx, w.Node, w.VMID, map[string]string{"digest": cfg.Str("digest")}, "net0", "ipconfig0", "nameserver")
	if e != nil || up == "" {
		return ErrRunnerVMIdentity
	}
	return c.WaitTask(ctx, up)
}

// ArmRunnerBoot only adds the expected controls to a stopped VM. A conflicting
// rule or option is not an invitation to adopt an unrelated attachment.
func (c *Client) ArmRunnerBoot(ctx context.Context, p RunnerBootProfile, admit func(context.Context) error) error {
	w, a := p.Identity, p.Attachment
	check := func() (VMConfig, error) {
		ob, cfg, err := c.runnerConfigOf(ctx, w)
		if err != nil || w.UUID == "" || !ob.Stopped || ob.UUID != w.UUID || (!p.config(cfg, false) && !p.config(cfg, true)) {
			return nil, &RunnerCheckError{"the stopped VM's identity, hardware or network card"}
		}
		if err = admit(ctx); err != nil {
			return nil, err
		}
		return cfg, nil
	}
	if _, err := check(); err != nil {
		return err
	}
	if err := c.runnerTopology(ctx, a, w.Node); err != nil {
		return &RunnerCheckError{"the runner network or the cluster firewall"}
	}
	if err := c.RunnerSource(ctx, w.Node, w.TemplateID, p.Version, w.Store, p.Disk); err != nil {
		return &RunnerCheckError{"the runner template or its store"}
	}
	if _, err := check(); err != nil {
		return err
	}
	if err := c.SetVMFirewallOptions(ctx, w.Node, w.VMID, a.firewallOptions()); err != nil {
		return err
	}
	sets, err := c.ListVMIPSets(ctx, w.Node, w.VMID)
	if err != nil {
		return err
	}
	if len(sets) == 0 {
		if _, err = check(); err != nil {
			return err
		}
		if err = c.CreateVMIPSet(ctx, w.Node, w.VMID, "ipfilter-net0", "proxcloud runner address"); err != nil {
			return err
		}
	} else if len(sets) != 1 || sets[0].Name != "ipfilter-net0" {
		return &RunnerCheckError{"the VM's address filter"}
	}
	entries, err := c.ListVMIPSetEntries(ctx, w.Node, w.VMID, "ipfilter-net0")
	if err != nil {
		return err
	}
	addresses, ok := a.missingFilter(entries)
	if !ok {
		return ErrRunnerVMIdentity
	}
	for _, cidr := range addresses {
		if _, err = check(); err != nil {
			return err
		}
		if err = c.AddVMIPSetEntry(ctx, w.Node, w.VMID, "ipfilter-net0", cidr, false); err != nil {
			return err
		}
	}
	// Proxmox ignores a position on a create and puts the new rule on top: the last rule goes in first, and what an
	// interrupted pass left is the end of the list.
	want := a.rules()
	rules, err := c.ListVMFirewallRules(ctx, w.Node, w.VMID)
	if err != nil {
		return err
	}
	if len(rules) > len(want) {
		return &RunnerCheckError{"the VM's firewall rules"}
	}
	missing := len(want) - len(rules)
	for i, r := range rules {
		if !runnerRuleMatches(r, want[missing+i], i) {
			return &RunnerCheckError{"the VM's firewall rules"}
		}
	}
	for i := missing - 1; i >= 0; i-- {
		if _, err = check(); err != nil {
			return err
		}
		if err = c.AddVMFirewallRule(ctx, w.Node, w.VMID, want[i]); err != nil {
			return err
		}
	}
	if err = c.runnerVMFence(ctx, p); err != nil {
		return err
	}
	cfg, err := check()
	if err != nil {
		return err
	}
	minutes := int(time.Until(p.Deadline) / time.Minute)
	smb, err := RunnerLifeSMBIOS(cfg, minutes)
	if err != nil {
		return err
	}
	up, err := c.SetVMConfig(ctx, w.Node, w.VMID, map[string]string{"net0": runnerNIC(a), "ipconfig0": runnerIP(a), "nameserver": a.Resolver, "smbios1": smb, "digest": cfg.Str("digest")})
	if err != nil || up == "" {
		return ErrRunnerVMIdentity
	}
	return c.WaitTask(ctx, up)
}

const (
	runnerJob        = "/run/pc-runner/jit"
	RunnerCanary     = "pc-smoke-only-v1"           // stands for a job in a test of the image
	RunnerCanaryRead = "/run/pc-runner/canary-read" // the launcher makes it once it has read the canary
)

// RunnerGuest is what a handoff needs of the guest agent.
type RunnerGuest interface {
	GuestWriteFile(ctx context.Context, node string, vmid int, path, content string) error
	GuestRun(ctx context.Context, node string, vmid int, timeout time.Duration, args ...string) (exit int, stdout, stderr string, err error)
}

// HandRunnerJob gives a runner VM its one job. The guest starts as soon as the file is there, and Proxmox opens, writes
// and closes a file in three steps: it is written under another name, and the rename shows it complete.
func HandRunnerJob(ctx context.Context, g RunnerGuest, node string, vmid int, content string) error {
	if err := g.GuestWriteFile(ctx, node, vmid, runnerJob+".new", content); err != nil {
		return err
	}
	exit, _, _, err := g.GuestRun(ctx, node, vmid, 10*time.Second, "/usr/bin/mv", "-T", runnerJob+".new", runnerJob)
	if err == nil && exit != 0 {
		err = fmt.Errorf("pve: the handoff to runner vm %d ended with code %d", vmid, exit)
	}
	return err
}
