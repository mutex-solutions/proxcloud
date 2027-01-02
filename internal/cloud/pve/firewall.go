package pve

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"
)

// Cluster firewall security groups (GET /cluster/firewall/groups). No pool scoping
// exists — tenancy is the platform's per-project name prefix + DB ownership rows.

// FirewallGroup is one row of GET /cluster/firewall/groups.
type FirewallGroup struct {
	Group   string `json:"group"`
	Comment string `json:"comment"`
	Digest  string `json:"digest"`
}

func (c *Client) ListFirewallGroups(ctx context.Context) ([]FirewallGroup, error) {
	var out []FirewallGroup
	if err := c.get(ctx, "/cluster/firewall/groups", nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// CreateFirewallGroup creates a security group (synchronous).
func (c *Client) CreateFirewallGroup(ctx context.Context, group, comment string) error {
	form := formVals{"group": group, "comment": comment}.values()
	return c.post(ctx, "/cluster/firewall/groups", form, nil)
}

func (c *Client) DeleteFirewallGroup(ctx context.Context, group string) error {
	err := c.delete(ctx, "/cluster/firewall/groups/"+url.PathEscape(group), nil, nil)
	if err != nil && IsNotFound(err) {
		return nil
	}
	return err
}

// FirewallRule is one rule of a group (GET /cluster/firewall/groups/{group}).
type FirewallRule struct {
	Pos     int    `json:"pos"`
	Type    string `json:"type"`   // "in" | "out" | "group"
	Action  string `json:"action"` // "ACCEPT" | "DROP" | "REJECT"
	Proto   string `json:"proto"`
	Source  string `json:"source"`
	Dest    string `json:"dest"`
	DPort   string `json:"dport"`
	SPort   string `json:"sport"`
	Enable  int    `json:"enable"`
	Comment string `json:"comment"`
	Digest  string `json:"digest,omitempty"`

	// Read only: a rule made in Proxmox may carry it, one made through the API never does.
	Macro string `json:"macro,omitempty"`
	// Iface limits a VM rule to a network device.
	Iface string `json:"iface,omitempty"`
	// ICMPType is Proxmox's name of an ICMP type (icmp.go). Read on every rule; written into a group's rule only
	// (AddFirewallRule).
	ICMPType string `json:"icmp-type,omitempty"`
}

func (c *Client) ListFirewallRules(ctx context.Context, group string) ([]FirewallRule, error) {
	var out []FirewallRule
	if err := c.get(ctx, "/cluster/firewall/groups/"+url.PathEscape(group), nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// AddFirewallRule puts a rule on top of a group (PVE ignores a position on a create). The ICMP type is sent here and
// not by ruleForm: that body is also the one of the cluster rules (tenant isolation) and of a VM's own rules, and
// rebuildIsolation posts cluster rules it read from Proxmox back. Those bodies stay what they were, whatever a rule
// read from Proxmox carries.
func (c *Client) AddFirewallRule(ctx context.Context, group string, r FirewallRule) error {
	form := ruleForm(r)
	if r.ICMPType != "" {
		form.Set("icmp-type", r.ICMPType)
	}
	return c.post(ctx, "/cluster/firewall/groups/"+url.PathEscape(group), form, nil)
}

// ruleForm is the create-rule body shared by group, cluster and VM rules. It never carries an ICMP type.
func ruleForm(r FirewallRule) url.Values {
	return formVals{
		"type":    r.Type,
		"action":  r.Action,
		"proto":   r.Proto,
		"source":  r.Source,
		"dest":    r.Dest,
		"dport":   r.DPort,
		"sport":   r.SPort,
		"comment": r.Comment,
		"enable":  "1",
	}.values()
}

// DeleteFirewallRule removes the rule at pos. A position names a rule only for the list it was read from: pass that
// list's digest and PVE refuses the delete when the group changed since ("" = no check, for a caller that empties
// the whole group).
func (c *Client) DeleteFirewallRule(ctx context.Context, group string, pos int, digest string) error {
	return c.delete(ctx, "/cluster/firewall/groups/"+url.PathEscape(group)+"/"+itoa0(pos), formVals{"digest": digest}.values(), nil)
}

// itoa0 is itoa that keeps "0" (rule positions are 0-based).
func itoa0(n int) string {
	if n == 0 {
		return "0"
	}
	return itoa(n)
}

// --- cluster firewall rules (/cluster/firewall/rules): the tenant isolation rules ---

func (c *Client) ListClusterFirewallRules(ctx context.Context) ([]FirewallRule, error) {
	var out []FirewallRule
	if err := c.get(ctx, "/cluster/firewall/rules", nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// AddClusterFirewallRule creates a rule. Lab-verified on PVE 9.2: new rules land at pos 0.
func (c *Client) AddClusterFirewallRule(ctx context.Context, r FirewallRule) error {
	return c.post(ctx, "/cluster/firewall/rules", ruleForm(r), nil)
}

// DeleteClusterFirewallRule removes the rule at pos; PVE refuses it when digest (of the list the
// position came from) no longer matches.
func (c *Client) DeleteClusterFirewallRule(ctx context.Context, pos int, digest string) error {
	return c.delete(ctx, "/cluster/firewall/rules/"+itoa0(pos), formVals{"digest": digest}.values(), nil)
}

// --- datacenter + VM firewall (/cluster/firewall/options, /nodes/{node}/qemu/{vmid}/firewall) ---

// DatacenterFirewallEnabled reads the cluster-wide master switch. Off (the PVE
// default) means no group, VM or cluster rule is enforced anywhere.
func (c *Client) DatacenterFirewallEnabled(ctx context.Context) (bool, error) {
	var out struct {
		Enable int `json:"enable"`
	}
	if err := c.get(ctx, "/cluster/firewall/options", nil, &out); err != nil {
		return false, err
	}
	return out.Enable >= 1, nil
}

// NodesWithoutNFTables lists the online nodes whose host firewall is not the
// nftables proxmox-firewall (host.fw `nftables: 1`): the stock iptables
// pve-firewall ignores FORWARD rules, so tenant isolation would silently be off
// there. Offline nodes cannot be asked and are skipped.
// Lab-verified (PVE 9.2): GET /nodes/{node}/firewall/options reports nftables as 0/1,
// readable with PVEAuditor on /nodes (absent = 0).
func (c *Client) NodesWithoutNFTables(ctx context.Context) ([]string, error) {
	nodes, err := c.Nodes(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, n := range nodes {
		if n.Status != "online" {
			continue
		}
		if on, err := c.NodeNFTables(ctx, n.Node); err != nil {
			return nil, err
		} else if !on {
			out = append(out, n.Node)
		}
	}
	slices.Sort(out)
	return out, nil
}

// NodeNFTables reads whether the host firewall of one node is the nftables one.
func (c *Client) NodeNFTables(ctx context.Context, node string) (bool, error) {
	var opts struct {
		NFTables int `json:"nftables"`
	}
	err := c.get(ctx, "/nodes/"+url.PathEscape(node)+"/firewall/options", nil, &opts)
	return opts.NFTables >= 1, err
}

// FirewallNotEnforcing reads whether the site applies firewall rules at all, and answers why not (reason "" = it
// does):
//   - the datacenter switch is off, so Proxmox enforces no group, VM or cluster rule;
//   - an online node runs the stock iptables firewall, which ignores the rules that isolate tenant networks;
//   - a VM's rule list names a security group the cluster does not hold, whoever made the VM: Proxmox then applies no
//     firewall change on that VM's node, keeps the node's last rule set and still answers every write with 200
//     (v0.14.0 spike, V9).
//
// warning is what is enforced only in part: a rule of one of this product's groups names an IP set the cluster does
// not hold, and Proxmox skips that one rule (V9). A rule somebody else wrote that names a missing set is not this
// product's state and changes nothing. An error means the site could not be asked, which is not an answer; a reason
// found is one whatever else could not be read (a node or VM that cannot be asked must not keep a site that is off
// looking enforcing).
func (c *Client) FirewallNotEnforcing(ctx context.Context) (reason, warning string, err error) {
	return c.firewallNotEnforcing(ctx, nil)
}

// nodesRefusingRules answers the online nodes whose firewall service could not apply the rules in the last minute. The
// service compiles the rules of all guests every few seconds and logs each failure, whatever its cause; the API has no
// other trace of it: the task list, the node's firewall options and every write look as on a healthy node. Reading the
// log takes Sys.Syslog on the node, which the documented roles do not have: a node that refuses it is left out
// (docs/proxmox-permissions.md has the grant, docs/cloud-integration.md the look by hand).
func (c *Client) nodesRefusingRules(ctx context.Context) ([]string, error) {
	nodes, err := c.AllNodes(ctx)
	if err != nil {
		return nil, err
	}
	// One failed round can be another program at work on nftables. A node that is stuck fails every one of them.
	const rounds = 3
	var stuck []string
	var failed error
	for _, n := range nodes {
		if n.Status != "online" {
			continue
		}
		var clock struct {
			Local int64 `json:"localtime"` // the log is asked by the node's own wall clock
		}
		base := "/nodes/" + url.PathEscape(n.Node)
		err := c.get(ctx, base+"/time", nil, &clock)
		var lines []struct {
			T string `json:"t"`
		}
		if err == nil {
			since := time.Unix(clock.Local-60, 0).UTC().Format("2006-01-02 15:04:05")
			err = c.get(ctx, base+"/syslog", url.Values{"service": {"proxmox-firewall"}, "since": {since}, "limit": {"500"}}, &lines)
		}
		if err != nil {
			if !IsForbidden(err) {
				failed = cmp.Or(failed, err)
			}
			continue
		}
		bad := 0
		for _, l := range lines {
			if strings.Contains(l.T, "error updating firewall rules") {
				bad++
			}
		}
		if bad >= rounds {
			stuck = append(stuck, n.Node)
		}
	}
	return stuck, failed
}

// firewallNotEnforcing is FirewallNotEnforcing with a repair (nil = none), which is asked about every VM that names a
// missing group, and about every template that names a group at all, and answers whether that reference is gone now.
func (c *Client) firewallNotEnforcing(ctx context.Context, repair func(ctx context.Context, vm ClusterResource, group string) bool) (reason, warning string, err error) {
	var why []string
	var failed error
	on, err := c.DatacenterFirewallEnabled(ctx)
	if err != nil {
		failed = err
	} else if !on {
		why = append(why, "the datacenter firewall is switched off (Datacenter > Firewall > Options): no security group, address filter or tenant isolation rule is enforced")
	}
	if legacy, err := c.NodesWithoutNFTables(ctx); err != nil {
		failed = cmp.Or(failed, err)
	} else if len(legacy) > 0 {
		why = append(why, "node "+strings.Join(legacy, ", ")+" runs the legacy iptables firewall (Node > Firewall > Options, nftables: 1), which does not isolate tenant networks")
	}
	frozen, skipped, err := c.missingFirewallRefs(ctx, repair)
	failed = cmp.Or(failed, err)
	why = append(why, frozen...)
	if len(why) == 0 && failed != nil {
		return "", "", failed
	}
	return strings.Join(why, "; "), strings.Join(skipped, "; "), nil
}

// missingFirewallRefs reads what the site's rules name and the cluster does not hold. frozen: per node, the VMs whose
// rule list names a security group that is gone (every VM the token sees, also one the product did not make: the
// node stops for all). skipped: the rules of this product's groups (tenant groups "st:...", the sandbox generations
// "proxcloud:...") whose source or destination names a cluster IP set that is gone. One GET per VM and per product
// group, as the security-group sync reads them. A VM or group that cannot be read is the error, and the reading goes
// on: what the others show is still an answer. A name missing from the first list is looked up once more in a list
// read after the rules: a group made and attached, or a set made and named, while this reads is not gone (each list
// is read again only when something is missing).
func (c *Client) missingFirewallRefs(ctx context.Context, repair func(ctx context.Context, vm ClusterResource, group string) bool) (frozen, skipped []string, failed error) {
	groups, err := c.ListFirewallGroups(ctx)
	if err != nil {
		return nil, nil, err
	}
	sets, err := c.ListClusterIPSets(ctx)
	if err != nil {
		return nil, nil, err
	}
	vms, err := c.ClusterResources(ctx, "vm")
	if err != nil {
		return nil, nil, err
	}
	heldGroup, heldSet := map[string]bool{}, map[string]bool{}
	for _, g := range groups {
		heldGroup[g.Group] = true
	}
	for _, s := range sets {
		heldSet[s.Name] = true
	}
	slices.SortFunc(vms, func(a, b ClusterResource) int {
		return cmp.Or(cmp.Compare(a.Node, b.Node), cmp.Compare(a.VMID, b.VMID))
	})
	type missing struct {
		vm         ClusterResource
		name, line string
	}
	vms = slices.DeleteFunc(vms, func(vm ClusterResource) bool { return vm.Type != "qemu" || vm.NodeDown })
	reads := c.vmFirewallRules(ctx, vms)
	var groupRefs, setRefs []missing
	for i, vm := range vms {
		read := reads[i]
		if read.gone || read.err != nil {
			failed = cmp.Or(failed, read.err)
			continue
		}
		for _, r := range read.rules {
			if r.Type == "group" && (!heldGroup[r.Action] || vm.Template == 1 && repair != nil) {
				groupRefs = append(groupRefs, missing{vm, r.Action, fmt.Sprintf("VM %d (%s) names the security group %s", vm.VMID, vm.Name, r.Action)})
			}
		}
	}
	failed = cmp.Or(failed, ctx.Err())
	if len(groupRefs) > 0 {
		if again, err := c.ListFirewallGroups(ctx); err == nil {
			for _, g := range again {
				heldGroup[g.Group] = true
			}
		}
	}
	var nodes []string
	perNode := map[string][]string{}
	for _, m := range groupRefs {
		held := heldGroup[m.name]
		if (!held || m.vm.Template == 1) && repair != nil && repair(ctx, m.vm, m.name) || held {
			continue
		}
		if perNode[m.vm.Node] == nil {
			nodes = append(nodes, m.vm.Node)
		}
		perNode[m.vm.Node] = append(perNode[m.vm.Node], m.line)
	}
	for _, n := range nodes {
		frozen = append(frozen, "node "+n+" applies no firewall change at all, because a VM there names a security group the cluster does not hold (delete that rule or make the group again): "+strings.Join(perNode[n], ", "))
	}
	for _, g := range groups {
		if _, _, ours := aliasProject(g.Comment); !ours && !strings.HasPrefix(g.Comment, "proxcloud:") {
			continue
		}
		rules, err := c.ListFirewallRules(ctx, g.Group)
		if err != nil {
			failed = cmp.Or(failed, err)
			continue
		}
		for _, r := range rules {
			for _, ref := range []string{r.Source, r.Dest} {
				name, isSet := strings.CutPrefix(ref, "+")
				if name = strings.TrimPrefix(name, "dc/"); isSet && !heldSet[name] {
					setRefs = append(setRefs, missing{ClusterResource{}, name, fmt.Sprintf("rule %d of the security group %s names the IP set %s, which the cluster does not hold: Proxmox skips that rule", r.Pos, g.Group, name)})
				}
			}
		}
	}
	if len(setRefs) > 0 {
		if again, err := c.ListClusterIPSets(ctx); err == nil {
			for _, s := range again {
				heldSet[s.Name] = true
			}
		}
	}
	for _, m := range setRefs {
		if !heldSet[m.name] {
			skipped = append(skipped, m.line)
		}
	}
	return frozen, skipped, failed
}

// vmRules is the answer of one VM's rule list.
type vmRules struct {
	rules []FirewallRule
	gone  bool // since the list
	err   error
}

// vmFirewallRules reads the rule list of every VM of vms, in their order, a few at a time against the cluster API. One
// that cannot be read does not stop the others, but a node that did not answer once is not asked again: a node has many
// VMs, each read would wait for it, and Proxmox lists a dead node as online for up to a minute. The row of one that
// moved since the list becomes the new one (ReadListed).
func (c *Client) vmFirewallRules(ctx context.Context, vms []ClusterResource) []vmRules {
	reads := make([]vmRules, len(vms))
	var scan errgroup.Group
	scan.SetLimit(8)
	var silent sync.Map // node to the error of its read
	for i, vm := range vms {
		if reads[i].err = ctx.Err(); reads[i].err != nil {
			continue
		}
		scan.Go(func() error {
			reads[i].gone, reads[i].err = c.ReadListed(ctx, vm, func(vm ClusterResource) (err error) {
				vms[i] = vm
				if err, ok := silent.Load(vm.Node); ok {
					return err.(error)
				}
				reads[i].rules, err = c.ListVMFirewallRules(ctx, vm.Node, vm.VMID)
				var late net.Error
				if IsNodeUnreachable(err) || errors.As(err, &late) && late.Timeout() {
					silent.Store(vm.Node, err)
				}
				return err
			})
			return nil
		})
	}
	_ = scan.Wait()
	return reads
}

func vmFirewallPath(node string, vmid int) string { return qemuPath(node, vmid) + "/firewall" }

// SetVMFirewallOptions PUTs VM firewall options (synchronous).
func (c *Client) SetVMFirewallOptions(ctx context.Context, node string, vmid int, opts map[string]string) error {
	return c.put(ctx, vmFirewallPath(node, vmid)+"/options", formVals(opts).values(), nil)
}

// AddVMFirewallRule puts a rule on top of the VM's own rules (PVE ignores a position on a create).
func (c *Client) AddVMFirewallRule(ctx context.Context, node string, vmid int, r FirewallRule) error {
	form := ruleForm(r)
	if r.Iface != "" {
		form.Set("iface", r.Iface)
	}
	return c.post(ctx, vmFirewallPath(node, vmid)+"/rules", form, nil)
}

// AddVMGroupRule references a security group from the VM's rules.
func (c *Client) AddVMGroupRule(ctx context.Context, node string, vmid int, group string) error {
	form := formVals{"type": "group", "action": group, "enable": "1"}.values()
	return c.post(ctx, vmFirewallPath(node, vmid)+"/rules", form, nil)
}

// putBackVMGroupRule writes a rule that references a security group as it was read, with all that Proxmox keeps of one.
func (c *Client) putBackVMGroupRule(ctx context.Context, node string, vmid int, r FirewallRule) error {
	form := formVals{"type": "group", "action": r.Action, "enable": itoa0(r.Enable), "iface": r.Iface, "comment": r.Comment}.values()
	return c.post(ctx, vmFirewallPath(node, vmid)+"/rules", form, nil)
}

// updateVMGroupRule gives the group rule at pos the settings of r, in its place.
func (c *Client) updateVMGroupRule(ctx context.Context, node string, vmid, pos int, digest string, r FirewallRule) error {
	form := formVals{"type": "group", "action": r.Action, "enable": itoa0(r.Enable), "iface": r.Iface, "comment": r.Comment, "digest": digest}.values()
	var unset []string
	if r.Iface == "" {
		unset = append(unset, "iface")
	}
	if r.Comment == "" {
		unset = append(unset, "comment")
	}
	if unset != nil {
		form.Set("delete", strings.Join(unset, ","))
	}
	return c.put(ctx, vmFirewallPath(node, vmid)+"/rules/"+itoa0(pos), form, nil)
}

// moveVMFirewallRule puts the rule at pos before the one at to, as the list was read. Proxmox ignores every setting sent
// with a move.
func (c *Client) moveVMFirewallRule(ctx context.Context, node string, vmid, pos, to int, digest string) error {
	return c.put(ctx, vmFirewallPath(node, vmid)+"/rules/"+itoa0(pos), formVals{"moveto": itoa0(to), "digest": digest}.values(), nil)
}

// IPSet is one row of GET .../firewall/ipset (or one entry of a set: CIDR).
type IPSet struct {
	Name    string `json:"name"`
	CIDR    string `json:"cidr"`
	NoMatch int    `json:"nomatch,omitempty"` // entry rows: 1 = an exception (`!cidr`) inside the set
	Comment string `json:"comment,omitempty"` // set rows
}

func (c *Client) ListVMIPSets(ctx context.Context, node string, vmid int) ([]IPSet, error) {
	var out []IPSet
	if err := c.get(ctx, vmFirewallPath(node, vmid)+"/ipset", nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *Client) ListVMIPSetEntries(ctx context.Context, node string, vmid int, name string) ([]IPSet, error) {
	var out []IPSet
	if err := c.get(ctx, vmFirewallPath(node, vmid)+"/ipset/"+url.PathEscape(name), nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *Client) CreateVMIPSet(ctx context.Context, node string, vmid int, name, comment string) error {
	form := formVals{"name": name, "comment": comment}.values()
	return c.post(ctx, vmFirewallPath(node, vmid)+"/ipset", form, nil)
}

// DeleteVMIPSet drops a set with its entries (force) — entry deletes would need
// the CIDR's "/" in the path.
func (c *Client) DeleteVMIPSet(ctx context.Context, node string, vmid int, name string) error {
	return c.delete(ctx, vmFirewallPath(node, vmid)+"/ipset/"+url.PathEscape(name), formVals{"force": "1"}.values(), nil)
}

// AddVMIPSetEntry adds a CIDR to a set of the VM's own; nomatch makes it an exception, as in AddClusterIPSetEntry.
func (c *Client) AddVMIPSetEntry(ctx context.Context, node string, vmid int, name, cidr string, nomatch bool) error {
	f := formVals{"cidr": cidr}
	if nomatch {
		f["nomatch"] = "1"
	}
	return c.post(ctx, vmFirewallPath(node, vmid)+"/ipset/"+url.PathEscape(name), f.values(), nil)
}

// DeleteVMIPSetEntry removes one entry, named as PVE lists it (a host without /32).
// ponytail: a network entry would put its "/" in the path; only host entries are removed this way.
func (c *Client) DeleteVMIPSetEntry(ctx context.Context, node string, vmid int, name, cidr string) error {
	return c.delete(ctx, vmFirewallPath(node, vmid)+"/ipset/"+url.PathEscape(name)+"/"+url.PathEscape(cidr), nil, nil)
}

// GetVMFirewallOptions reads the VM firewall options (absent keys are PVE's defaults).
func (c *Client) GetVMFirewallOptions(ctx context.Context, node string, vmid int) (map[string]any, error) {
	out := map[string]any{}
	if err := c.get(ctx, vmFirewallPath(node, vmid)+"/options", nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// ListVMFirewallRules lists the VM's own rules, group references included.
func (c *Client) ListVMFirewallRules(ctx context.Context, node string, vmid int) ([]FirewallRule, error) {
	var out []FirewallRule
	if err := c.get(ctx, vmFirewallPath(node, vmid)+"/rules", nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// listedVMRules is ListVMFirewallRules for a VM that a list named. One that is gone since has no rule.
func (c *Client) listedVMRules(ctx context.Context, vm ClusterResource) (rules []FirewallRule, err error) {
	gone, err := c.ReadListed(ctx, vm, func(vm ClusterResource) (err error) {
		rules, err = c.ListVMFirewallRules(ctx, vm.Node, vm.VMID)
		return err
	})
	if gone || err != nil {
		return nil, err
	}
	return rules, nil
}

// DeleteVMFirewallRule removes the VM rule at pos; PVE refuses it when digest no longer matches.
func (c *Client) DeleteVMFirewallRule(ctx context.Context, node string, vmid, pos int, digest string) error {
	return c.delete(ctx, vmFirewallPath(node, vmid)+"/rules/"+itoa0(pos), formVals{"digest": digest}.values(), nil)
}

// --- cluster IP sets (/cluster/firewall/ipset), referenced from rules as +dc/<name> ---

func (c *Client) ListClusterIPSets(ctx context.Context) ([]IPSet, error) {
	var out []IPSet
	if err := c.get(ctx, "/cluster/firewall/ipset", nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *Client) ListClusterIPSetEntries(ctx context.Context, name string) ([]IPSet, error) {
	var out []IPSet
	if err := c.get(ctx, "/cluster/firewall/ipset/"+url.PathEscape(name), nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *Client) CreateClusterIPSet(ctx context.Context, name, comment string) error {
	return c.post(ctx, "/cluster/firewall/ipset", formVals{"name": name, "comment": comment}.values(), nil)
}

// AddClusterIPSetEntry adds a CIDR (PVE 9.2 takes no range and no zero prefix there); nomatch makes it an exception.
func (c *Client) AddClusterIPSetEntry(ctx context.Context, name, cidr string, nomatch bool) error {
	f := formVals{"cidr": cidr}
	if nomatch {
		f["nomatch"] = "1"
	}
	return c.post(ctx, "/cluster/firewall/ipset/"+url.PathEscape(name), f.values(), nil)
}

// DeleteClusterIPSetEntry removes one entry, named as PVE lists it (a host without /32). Absent is success.
func (c *Client) DeleteClusterIPSetEntry(ctx context.Context, name, cidr string) error {
	err := c.delete(ctx, "/cluster/firewall/ipset/"+url.PathEscape(name)+"/"+url.PathEscape(cidr), nil, nil)
	if err != nil && IsNotFound(err) {
		return nil
	}
	return err
}

// DeleteClusterIPSet drops a set with its entries.
func (c *Client) DeleteClusterIPSet(ctx context.Context, name string) error {
	err := c.delete(ctx, "/cluster/firewall/ipset/"+url.PathEscape(name), formVals{"force": "1"}.values(), nil)
	if err != nil && IsNotFound(err) {
		return nil
	}
	return err
}
