package pve

import (
	"context"
	"net/url"
	"slices"
	"strings"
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

	// Read only: a rule made in Proxmox may carry them, one made through the API never does.
	Macro    string `json:"macro,omitempty"`
	ICMPType string `json:"icmp-type,omitempty"`
}

func (c *Client) ListFirewallRules(ctx context.Context, group string) ([]FirewallRule, error) {
	var out []FirewallRule
	if err := c.get(ctx, "/cluster/firewall/groups/"+url.PathEscape(group), nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// AddFirewallRule appends a rule to a group.
func (c *Client) AddFirewallRule(ctx context.Context, group string, r FirewallRule) error {
	return c.post(ctx, "/cluster/firewall/groups/"+url.PathEscape(group), ruleForm(r), nil)
}

// ruleForm is the create-rule body shared by group and cluster rules.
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
		var opts struct {
			NFTables int `json:"nftables"`
		}
		if err := c.get(ctx, "/nodes/"+url.PathEscape(n.Node)+"/firewall/options", nil, &opts); err != nil {
			return nil, err
		}
		if opts.NFTables < 1 {
			out = append(out, n.Node)
		}
	}
	slices.Sort(out)
	return out, nil
}

// FirewallNotEnforcing reads whether the site applies firewall rules at all, and answers why not ("" = it does): the
// datacenter switch is off, so Proxmox enforces no group, VM or cluster rule, or an online node runs the stock
// iptables firewall, which ignores the rules that isolate tenant networks. It reads the two options and no rule: a
// rule somebody else wrote, also one that names a set that is gone, is not this product's state. An error means the
// site could not be asked, which is not an answer. With the switch read as off the answer is known whatever the nodes
// say: a node that cannot be asked then must not hold it back.
func (c *Client) FirewallNotEnforcing(ctx context.Context) (string, error) {
	on, err := c.DatacenterFirewallEnabled(ctx)
	if err != nil {
		return "", err
	}
	legacy, err := c.NodesWithoutNFTables(ctx)
	if err != nil && on {
		return "", err
	}
	var why []string
	if !on {
		why = append(why, "the datacenter firewall is switched off (Datacenter > Firewall > Options): no security group, address filter or tenant isolation rule is enforced")
	}
	if len(legacy) > 0 {
		why = append(why, "node "+strings.Join(legacy, ", ")+" runs the legacy iptables firewall (Node > Firewall > Options, nftables: 1), which does not isolate tenant networks")
	}
	return strings.Join(why, "; "), nil
}

func vmFirewallPath(node string, vmid int) string { return qemuPath(node, vmid) + "/firewall" }

// SetVMFirewallOptions PUTs VM firewall options (synchronous).
func (c *Client) SetVMFirewallOptions(ctx context.Context, node string, vmid int, opts map[string]string) error {
	return c.put(ctx, vmFirewallPath(node, vmid)+"/options", formVals(opts).values(), nil)
}

// AddVMFirewallRule appends a rule to the VM's own rules (the platform seed's ACCEPT rows).
func (c *Client) AddVMFirewallRule(ctx context.Context, node string, vmid int, r FirewallRule) error {
	return c.post(ctx, vmFirewallPath(node, vmid)+"/rules", ruleForm(r), nil)
}

// AddVMGroupRule references a security group from the VM's rules.
func (c *Client) AddVMGroupRule(ctx context.Context, node string, vmid int, group string) error {
	form := formVals{"type": "group", "action": group, "enable": "1"}.values()
	return c.post(ctx, vmFirewallPath(node, vmid)+"/rules", form, nil)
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

func (c *Client) AddVMIPSetEntry(ctx context.Context, node string, vmid int, name, cidr string) error {
	return c.post(ctx, vmFirewallPath(node, vmid)+"/ipset/"+url.PathEscape(name), formVals{"cidr": cidr}.values(), nil)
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

// DeleteClusterIPSet drops a set with its entries.
func (c *Client) DeleteClusterIPSet(ctx context.Context, name string) error {
	err := c.delete(ctx, "/cluster/firewall/ipset/"+url.PathEscape(name), formVals{"force": "1"}.values(), nil)
	if err != nil && IsNotFound(err) {
		return nil
	}
	return err
}
