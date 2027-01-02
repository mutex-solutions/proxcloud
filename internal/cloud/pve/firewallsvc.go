package pve

// firewallsvc.go — SECURITY_GROUP over cluster firewall groups. Group ids are
// opaque ("g"+random base36 — PVE caps group names hard) and ownership rides the
// COMMENT ("st:<projectID>:<display name>", the vnet-alias discipline) because
// groups have no pool scoping. VM attach = a per-VM firewall rule referencing the
// group + the VM firewall switched on.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

// CreateSecurityGroup creates a project-owned firewall group; returns its id.
func (s *Service) CreateSecurityGroup(ctx context.Context, projectID, name string) (string, error) {
	return s.createGroup(ctx, OwnershipAlias(projectID, name))
}

func (s *Service) createGroup(ctx context.Context, comment string) (string, error) {
	groups, err := s.C.ListFirewallGroups(ctx)
	if err != nil {
		return "", err
	}
	taken := map[string]bool{}
	for _, g := range groups {
		taken[g.Group] = true
	}
	id := ""
	for range 8 {
		cand := "g" + randBase36(7)
		if !taken[cand] {
			id = cand
			break
		}
	}
	if id == "" {
		return "", fmt.Errorf("pve: could not allocate a group id")
	}
	if err := s.C.CreateFirewallGroup(ctx, id, comment); err != nil {
		return "", err
	}
	return id, nil
}

// SecurityGroupUsage counts, from Proxmox as it is now, what a project's limits are held against: the groups the
// tenant made, and (with countRules) the rules in them plus those of the group addTo, the one a rule is about to be
// added to. What the platform makes is not the tenant's to be refused for: one group named "default" and every k8s-
// group are not counted, and neither are their rules, except those of addTo (a rule added there is the tenant's
// write). A read that fails is an error, never a lower count.
func (s *Service) SecurityGroupUsage(ctx context.Context, projectID, addTo string, countRules bool) (groups, rules int, err error) {
	all, err := s.C.ListFirewallGroups(ctx)
	if err != nil {
		return 0, 0, err
	}
	defaultSeen := false
	for _, g := range all {
		pid, name, ok := aliasProject(g.Comment)
		if !ok || pid != projectID {
			continue
		}
		platformMade := IsWorkerGroupName(name) || (name == DefaultSecurityGroupName && !defaultSeen)
		defaultSeen = defaultSeen || name == DefaultSecurityGroupName
		if !platformMade {
			groups++
		}
		if countRules && (!platformMade || g.Group == addTo) {
			rs, err := s.C.ListFirewallRules(ctx, g.Group)
			if err != nil {
				return 0, 0, err
			}
			rules += len(rs)
		}
	}
	return groups, rules, nil
}

// FirewallFileWarnLines is the size of the datacenter's firewall file above which the operator is warned. Every node
// renders the whole file on every firewall cycle, and every write and read of it costs in proportion: by the growth
// measured on the lab's three nodes a change takes 10 s to be enforced at about 5,000 rules and set entries (spike V8:
// measured up to about 2,700, two points; to be measured again on .105).
const FirewallFileWarnLines = 5000

// FirewallFileLines counts the rules and set entries of the datacenter's firewall file (cluster.fw): its own rule
// list, every group's rules and every IP set's entries, whoever made them, since the cost is the file's. It reads
// one list per group and per set.
func (s *Service) FirewallFileLines(ctx context.Context) (int, error) {
	rules, err := s.C.ListClusterFirewallRules(ctx)
	if err != nil {
		return 0, err
	}
	n := len(rules)
	groups, err := s.C.ListFirewallGroups(ctx)
	if err != nil {
		return 0, err
	}
	for _, g := range groups {
		rs, err := s.C.ListFirewallRules(ctx, g.Group)
		if err != nil {
			return 0, err
		}
		n += len(rs)
	}
	sets, err := s.C.ListClusterIPSets(ctx)
	if err != nil {
		return 0, err
	}
	for _, set := range sets {
		entries, err := s.C.ListClusterIPSetEntries(ctx, set.Name)
		if err != nil {
			return 0, err
		}
		n += len(entries)
	}
	return n, nil
}

// ownedGroup verifies a group's ownership comment; nil = absent.
func (s *Service) ownedGroup(ctx context.Context, projectID, groupID string) (*FirewallGroup, error) {
	groups, err := s.C.ListFirewallGroups(ctx)
	if err != nil {
		return nil, err
	}
	for i := range groups {
		if groups[i].Group == groupID {
			if pid, _, ok := aliasProject(groups[i].Comment); !ok || pid != projectID {
				return nil, fmt.Errorf("pve: group %s is not owned by project %s", groupID, projectID)
			}
			return &groups[i], nil
		}
	}
	return nil, nil
}

// errGroupInUse is the refusal of a delete while VMs reference the group; it names them all.
func errGroupInUse(users []string) error {
	what := "server "
	if len(users) > 1 {
		what = "servers "
	}
	return conflictf("This security group is in use by %s%s. Detach it first", what, strings.Join(users, ", "))
}

// DeleteSecurityGroup removes an owned group (idempotent on absent). It is refused while a VM of the cluster
// references the group (naming every one) or one cannot be read, while a clone of the project that was cut off may
// reference it, and while a rule of another group names its members.
//
// The look at the VMs is here and under the lock every attach takes, not in the caller: Proxmox deletes a group a VM
// still references without a word, and from then on that VM's node applies no firewall change at all (spike V9). No
// caller may get that wrong.
func (s *Service) DeleteSecurityGroup(ctx context.Context, projectID, groupID string) error {
	return s.fwLocked(ctx, func(ctx context.Context) error {
		if g, err := s.ownedGroup(ctx, projectID, groupID); err != nil || g == nil {
			return err
		}
		if err := s.refuseCutClones(ctx, projectID); err != nil {
			return err
		}
		return s.deleteSecurityGroup(ctx, projectID, groupID)
	})
}

// deleteSecurityGroup is DeleteSecurityGroup under the caller's lock, without the look for cut off clones: a cluster's
// group is never on a server that can be copied. Every VM of the pool counts, a cluster's workers too: the platform
// takes the group off them before it deletes it.
func (s *Service) deleteSecurityGroup(ctx context.Context, projectID, groupID string) error {
	g, err := s.ownedGroup(ctx, projectID, groupID)
	if err != nil || g == nil {
		return err
	}
	users, err := s.groupUsers(ctx, projectID, groupID, "")
	if err != nil {
		return err
	}
	if len(users) > 0 {
		return errGroupInUse(users)
	}
	if err := s.refuseNamedGroup(ctx, projectID, groupID); err != nil {
		return err
	}
	return s.removeGroup(ctx, projectID, groupID)
}

// refuseNamedGroup refuses the delete of a group whose members a rule of another group allows: deleted, that rule
// would name nothing. The rule is named, so the tenant knows what to delete first.
func (s *Service) refuseNamedGroup(ctx context.Context, projectID, groupID string) error {
	groups, err := s.projectGroups(ctx, projectID)
	if err != nil {
		return err
	}
	named, err := s.namedGroups(ctx, groups)
	if err != nil {
		return err
	}
	for _, n := range named[groupID] {
		if n.Group != groupID {
			return conflictf("Rule %s of security group %s allows the members of this group. Delete that rule first", SecurityGroupRuleID(n.Group, n.Rule), groups[n.Group])
		}
	}
	return nil
}

// removeGroup deletes a group no VM references and no other group's rule names: its rules, the group, then its
// member set and the sets only its rules named (rule before set). The caller holds the lock and has made sure.
func (s *Service) removeGroup(ctx context.Context, projectID, groupID string) error {
	if err := s.deleteGroupRules(ctx, groupID); err != nil {
		return err
	}
	if err := s.C.DeleteFirewallGroup(ctx, groupID); err != nil {
		return err
	}
	return s.dropUnnamedMemberSets(ctx, projectID)
}

// deleteGroupRules empties a group. PVE refuses to delete a NON-EMPTY group ("Security group 'x' is not empty"), so
// the rules go first — top-down, since deleting a rule renumbers the ones below it.
func (s *Service) deleteGroupRules(ctx context.Context, groupID string) error {
	rules, err := s.C.ListFirewallRules(ctx, groupID)
	if err != nil {
		return err
	}
	for i := len(rules) - 1; i >= 0; i-- {
		if err := s.C.DeleteFirewallRule(ctx, groupID, rules[i].Pos, ""); err != nil {
			return err
		}
	}
	return nil
}

// DeleteProjectSecurityGroups removes every group the project owns (teardown, once its VMs are gone), in the one
// order that leaves nothing dangling on the way (rule A4): every reference a VM of the project still holds to one of
// the groups, then the rules of all the groups (two groups may name each other), then the groups, then the member
// sets. A VM that cannot be read, one outside the project that names a group, or a clone of the project that was cut
// off refuses it before a reference of the project is dropped.
func (s *Service) DeleteProjectSecurityGroups(ctx context.Context, projectID string) error {
	return s.fwLocked(ctx, func(ctx context.Context) error {
		all, err := s.C.ListFirewallGroups(ctx)
		if err != nil {
			return err
		}
		groups := map[string]bool{}
		for _, g := range all { // with those left unfinished
			if pid, _, ok := aliasProject(strings.TrimPrefix(g.Comment, buildingGroup)); ok && pid == projectID {
				groups[g.Group] = true
			}
		}
		if len(groups) > 0 {
			if err := s.refuseCutClones(ctx, projectID); err != nil {
				return err
			}
			vms, err := s.vmsNaming(ctx, s.PoolFor(projectID), groups)
			if err != nil {
				return err
			}
			for _, vm := range vms {
				if vm.Pool != s.PoolFor(projectID) {
					return errGroupHeldOutside(vm)
				}
			}
			for _, vm := range vms {
				if err := s.dropGroupRefs(ctx, vm.Node, vm.VMID, func(r FirewallRule) bool { return groups[r.Action] }); err != nil {
					return fmt.Errorf("pve: VM %d (%s): %w", vm.VMID, vm.Name, err)
				}
			}
			// A clone made before its source was cleaned carries the reference: look again.
			if len(vms) > 0 {
				if err := s.refuseCutClones(ctx, projectID); err != nil {
					return err
				}
				if vms, err = s.vmsNaming(ctx, s.PoolFor(projectID), groups); err != nil {
					return err
				}
				if len(vms) > 0 {
					return conflictf("VM %d got a security group of this project while the groups were being deleted. Try again", vms[0].VMID)
				}
			}
		}
		for id := range groups {
			if err := s.deleteGroupRules(ctx, id); err != nil {
				return err
			}
		}
		for id := range groups {
			if err := s.C.DeleteFirewallGroup(ctx, id); err != nil {
				return err
			}
		}
		sets, err := s.projectMemberSets(ctx, projectID)
		if err != nil {
			return err
		}
		for _, set := range sets {
			if err := s.C.DeleteClusterIPSet(ctx, set); err != nil {
				return err
			}
		}
		return nil
	})
}

// dropGroupRefs deletes every rule of a VM's firewall that references a group and match selects (as groupRules gives it), one at a time: a delete
// changes the list's digest, so the list is read again before the next. The bound is for a Proxmox that answers a
// delete and keeps the rule.
func (s *Service) dropGroupRefs(ctx context.Context, node string, vmid int, match func(r FirewallRule) bool) error {
	const passes = 64
	for range passes {
		rules, err := s.C.ListVMFirewallRules(ctx, node, vmid)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(rules, func(r FirewallRule) bool { return slices.ContainsFunc(groupRules([]FirewallRule{r}), match) })
		if i < 0 {
			return nil
		}
		if err := s.C.DeleteVMFirewallRule(ctx, node, vmid, rules[i].Pos, rules[i].Digest); err != nil {
			return err
		}
	}
	return fmt.Errorf("pve: vm %d still references a group of its project after %d deletes", vmid, passes)
}

// groupRules are the rules of a VM that name a group, in their order, without what only the list they were read from
// gives them.
func groupRules(rules []FirewallRule) []FirewallRule {
	var out []FirewallRule
	for _, r := range rules {
		if r.Type == "group" {
			r.Pos, r.Digest = 0, ""
			out = append(out, r)
		}
	}
	return out
}

// setServerGroups makes the VM's rules that name a group those of groups whose group the cluster holds, each with its
// settings: one that is switched off stays so. Rules that name no group stay as they are, and a group that is there keeps
// its place among them: above a DROP its ACCEPTs would count. Only one in the wrong order moves, and only down. It takes the
// lock of a group delete, so a group it names is not deleted meanwhile. The caller still holds the server lock.
func (s *Service) setServerGroups(ctx context.Context, vm *ClusterResource, groups []FirewallRule) error {
	ctx, cancel := context.WithTimeout(ctx, opTimeout)
	defer cancel()
	return s.fwLocked(ctx, func(ctx context.Context) error {
		held, err := s.C.ListFirewallGroups(ctx)
		if err != nil {
			return err
		}
		want := slices.DeleteFunc(slices.Clone(groups), func(r FirewallRule) bool {
			return !slices.ContainsFunc(held, func(g FirewallGroup) bool { return g.Group == r.Action })
		})
		const maxWrites = 256
		for range maxWrites { // one write for each read: it moves the rules below it
			rules, err := s.C.ListVMFirewallRules(ctx, vm.Node, vm.VMID)
			if err != nil {
				return err
			}
			write := s.nextGroupRuleWrite(vm, rules, want)
			if write == nil {
				return nil
			}
			if err := write(ctx); err != nil {
				return err
			}
		}
		return fmt.Errorf("pve: vm %d still has unexpected group references after %d writes", vm.VMID, maxWrites)
	})
}

// nextGroupRuleWrite is the next step from rules to group rules that are want, in this order. Nil = they are.
func (s *Service) nextGroupRuleWrite(vm *ClusterResource, rules, want []FirewallRule) func(context.Context) error {
	plain := func(r FirewallRule) FirewallRule {
		r.Pos, r.Digest = 0, ""
		return r
	}
	var write func(context.Context) error
	used, last := map[int]bool{}, -1
	for _, w := range want {
		at, best := -1, 0
		for i, r := range rules {
			if r.Type != "group" || r.Action != w.Action || used[i] {
				continue
			}
			rank := 1
			if plain(r) == w {
				rank++
			}
			if i > last {
				rank += 2
			}
			if rank > best {
				at, best = i, rank
			}
		}
		if at >= 0 {
			used[at] = true
		}
		if write == nil {
			switch {
			case at < 0: // lands on top, and the next step moves it below the group before it
				write = func(ctx context.Context) error { return s.C.putBackVMGroupRule(ctx, vm.Node, vm.VMID, w) }
			case at < last:
				r, to := rules[at], rules[last].Pos+1
				write = func(ctx context.Context) error {
					return s.C.moveVMFirewallRule(ctx, vm.Node, vm.VMID, r.Pos, to, r.Digest)
				}
			case plain(rules[at]) != w:
				r := rules[at]
				write = func(ctx context.Context) error {
					return s.C.updateVMGroupRule(ctx, vm.Node, vm.VMID, r.Pos, r.Digest, w)
				}
			}
		}
		last = max(last, at)
	}
	for i, r := range rules { // first: a node applies no firewall change while a VM names a missing group
		if r.Type == "group" && !used[i] {
			return func(ctx context.Context) error {
				return s.C.DeleteVMFirewallRule(ctx, vm.Node, vm.VMID, r.Pos, r.Digest)
			}
		}
	}
	return write
}

// tenantGroupID is the form of the ids CreateSecurityGroup makes.
var tenantGroupID = regexp.MustCompile(`^g[0-9a-z]{7}$`)

// CheckFirewall is the sync's Client.FirewallNotEnforcing, with what the log of each node's firewall service says
// (nodesRefusingRules). A VM in a project's pool that names a missing group of this product loses that reference, so its
// node applies firewall changes again, and is not part of the answer. An image loses a reference to a group that is
// there too: a server made from it gets its own groups, and a clone of it that a crash cuts off would keep the
// reference where the portal cannot see it (Proxmox puts a clone into its pool only at the end).
func (s *Service) CheckFirewall(ctx context.Context) (reason, warning string, err error) {
	reason, warning, err = s.C.firewallNotEnforcing(ctx, s.dropStaleGroup)
	if err != nil {
		return "", "", err
	}
	stuck, err := s.C.nodesRefusingRules(ctx)
	if reason == "" && len(stuck) == 0 && err != nil {
		return "", "", err
	}
	if len(stuck) > 0 {
		if reason != "" {
			reason += "; "
		}
		reason += "the firewall service of node " + strings.Join(stuck, ", ") + " cannot apply its rules and keeps the last ones: servers started or moved there run without their security groups (journalctl -u proxmox-firewall on the node says why; it can be a VM that the portal does not see: docs/cloud-integration.md, \"A clone that was cut off\")"
	}
	return reason, warning, nil
}

// dropStaleGroup takes the reference of vm to group out and answers whether it did: to a group that is missing, and for
// an image to any group of the product. What the product did not make stays: a VM outside the project pools, and a
// group with another form of id. So does everything while the cluster holds
// no group of the product at all: that is a lost firewall file, and once it is back the references are right again.
func (s *Service) dropStaleGroup(ctx context.Context, vm ClusterResource, group string) bool {
	if refuseMetalPort(vm.Pool, vm.Tags) != nil {
		return false
	}
	if project, ok := strings.CutPrefix(vm.Pool, s.PoolPrefix); !ok || project == "" || !tenantGroupID.MatchString(group) {
		return false
	}
	dropped := false
	err := s.fwLocked(ctx, func(ctx context.Context) error {
		groups, err := s.C.ListFirewallGroups(ctx)
		if err != nil {
			return err
		}
		ours := func(g FirewallGroup) bool { _, _, ok := aliasProject(g.Comment); return ok }
		if !slices.ContainsFunc(groups, ours) || slices.ContainsFunc(groups, func(g FirewallGroup) bool {
			return g.Group == group && (vm.Template != 1 || !ours(g))
		}) {
			return nil
		}
		dropped = true
		return s.dropGroupRefs(ctx, vm.Node, vm.VMID, func(r FirewallRule) bool { return r.Action == group })
	})
	if err != nil {
		slog.Error("pve firewall: a reference to a security group that is gone or that an image does not need stays", "vmid", vm.VMID, "node", vm.Node, "group", group, "err", err)
		return false
	}
	if dropped {
		slog.Warn("pve firewall: took a reference to a security group that is gone or that an image does not need out of a VM", "vmid", vm.VMID, "node", vm.Node, "group", group)
	}
	return dropped
}

// SGAddRule appends a rule to an owned group. A remote made with RemoteGroupRef is resolved first (ensureRuleRemote).
func (s *Service) SGAddRule(ctx context.Context, projectID, groupID string, r FirewallRule) error {
	if strings.HasPrefix(r.Comment, metalWorkerRulePrefix) {
		return conflictf("The Metal worker rule prefix is reserved")
	}
	g, err := s.ownedGroup(ctx, projectID, groupID)
	if err != nil {
		return err
	}
	if g == nil {
		return fmt.Errorf("pve: group %s not found", groupID)
	}
	return s.fwLocked(ctx, func(ctx context.Context) error {
		// Set before rule: a rule whose remote is a group is written only once that group's member set is there.
		if err := s.ensureRuleRemote(ctx, projectID, r); err != nil {
			return err
		}
		return s.C.AddFirewallRule(ctx, groupID, r)
	})
}

// SecurityGroupRuleID is the id a rule is listed and deleted by: "<group>-<pos>-<fingerprint of its content>". A
// position alone names whatever rule sits there now (a new rule lands at 0 and shifts the rest), so an id read from
// an older list stops matching once the rule moved or changed.
func SecurityGroupRuleID(group string, r FirewallRule) string {
	parts := []string{r.Type, r.Action, r.Proto, r.Source, r.Dest, r.DPort, r.SPort, r.Comment}
	// Two rules that differ in the ICMP type alone are two rules. Added only when set, so the id of every other
	// rule is the one it had before the API wrote ICMP types.
	if r.ICMPType != "" {
		parts = append(parts, r.ICMPType)
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return group + "-" + strconv.Itoa(r.Pos) + "-" + hex.EncodeToString(sum[:4])
}

// sgRuleChanged is the refusal of a delete whose rule is not in the group as the caller listed it.
func sgRuleChanged() error {
	return &ConflictError{Msg: "The rules of this security group have changed. Refresh the list and try again"}
}

// SGDeleteRule removes the rule of an owned group that is listed under ruleID now; a ConflictError when none is.
func (s *Service) SGDeleteRule(ctx context.Context, projectID, groupID, ruleID string) error {
	g, err := s.ownedGroup(ctx, projectID, groupID)
	if err != nil {
		return err
	}
	if g == nil {
		return fmt.Errorf("pve: group %s not found", groupID)
	}
	return s.fwLocked(ctx, func(ctx context.Context) error {
		rules, err := s.C.ListFirewallRules(ctx, groupID)
		if err != nil {
			return err
		}
		for _, r := range rules {
			if SecurityGroupRuleID(groupID, r) != ruleID {
				continue
			}
			if strings.HasPrefix(r.Comment, metalWorkerRulePrefix) {
				return conflictf("A Metal worker binding owns this firewall rule")
			}
			// The digest closes the gap between this read and the delete. PVE's refusal text is from its source
			// (assert_if_modified), not from a lab run.
			err := s.C.DeleteFirewallRule(ctx, groupID, r.Pos, r.Digest)
			if err != nil && strings.Contains(err.Error(), "detected modified configuration") {
				return sgRuleChanged()
			}
			if err == nil {
				s.afterRuleGone(ctx, projectID, r)
			}
			return err
		}
		return sgRuleChanged()
	})
}

// afterRuleGone deletes the member set the removed rule named when no other rule names it (rule before set). The
// rule is gone either way, so a failure here is not the caller's: a set no rule names admits nobody, and the sync
// deletes it (ReconcileMemberSets).
func (s *Service) afterRuleGone(ctx context.Context, projectID string, r FirewallRule) {
	if RemoteGroupOf(ruleRemote(r)) != "" {
		_ = s.dropUnnamedMemberSets(ctx, projectID)
	}
}

// sameGroupRule: two rules say the same thing, wherever they sit in the group (every field SecurityGroupRuleID
// fingerprints).
func sameGroupRule(a, b FirewallRule) bool {
	a.Pos, a.Digest, a.Enable, a.Iface = 0, "", 0, ""
	b.Pos, b.Digest, b.Enable, b.Iface = 0, "", 0, ""
	return a == b
}

// apiDPort is a destination port as the API writes one: none, "n" or "n:m".
var apiDPort = regexp.MustCompile(`^(\d+(:\d+)?)?$`)

// madeOutsideAPI: the rule says something a rule of the API cannot (the API writes enabled ACCEPT rules with a
// protocol, one port or range or an ICMP type of protocol icmp, and a remote on the far side). An operator made it
// in Proxmox, and an edit through the API would drop that part: a DROP becomes an ACCEPT, "80,443" becomes every
// port, a rule switched off is in force again.
func madeOutsideAPI(r FirewallRule) bool {
	if strings.HasPrefix(r.Comment, metalWorkerRulePrefix) {
		return true
	}
	wrongSide := (r.Type == "in" && r.Dest != "") || (r.Type == "out" && r.Source != "")
	return (r.Type != "in" && r.Type != "out") || r.Action != "ACCEPT" || r.Enable == 0 || r.SPort != "" || r.Macro != "" ||
		foreignICMPType(r) || wrongSide || !apiDPort.MatchString(r.DPort)
}

// foreignICMPType: the rule has an ICMP type the API does not write: a name outside the table of icmp.go ("any"
// among them), or one of another protocol (ICMPv6).
func foreignICMPType(r FirewallRule) bool {
	_, _, known := ICMPTypeOf(r.ICMPType)
	return r.ICMPType != "" && (r.Proto != "icmp" || !known)
}

// SGReplaceRule puts r where the rule listed under ruleID is: the edit of a rule. PVE has no call that swaps a
// group rule for another with a check on what it replaces, so this adds the new rule and then deletes the old one.
// In that order there is no moment without either: deleting first would cut the traffic the rule allows, and
// lose the rule if the add were refused. A group that changed between the two steps keeps both rules, and the
// ConflictError says so.
func (s *Service) SGReplaceRule(ctx context.Context, projectID, groupID, ruleID string, r FirewallRule) error {
	if strings.HasPrefix(r.Comment, metalWorkerRulePrefix) {
		return conflictf("The Metal worker rule prefix is reserved")
	}
	g, err := s.ownedGroup(ctx, projectID, groupID)
	if err != nil {
		return err
	}
	if g == nil {
		return fmt.Errorf("pve: group %s not found", groupID)
	}
	return s.fwLocked(ctx, func(ctx context.Context) error { return s.replaceRule(ctx, projectID, groupID, ruleID, r) })
}

// replaceRule is SGReplaceRule on a group that is the project's, under the caller's lock.
func (s *Service) replaceRule(ctx context.Context, projectID, groupID, ruleID string, r FirewallRule) error {
	rules, err := s.C.ListFirewallRules(ctx, groupID)
	if err != nil {
		return err
	}
	var old *FirewallRule
	for i := range rules {
		if SecurityGroupRuleID(groupID, rules[i]) == ruleID {
			old = &rules[i]
		}
	}
	if old == nil {
		return sgRuleChanged()
	}
	if madeOutsideAPI(*old) {
		return &ConflictError{Msg: "This rule was made outside ProxCloud and holds settings an edit here would lose. Delete it and add a new rule instead"}
	}
	if sameGroupRule(*old, r) {
		return nil
	}
	if err := s.ensureRuleRemote(ctx, projectID, r); err != nil {
		return err
	}
	if err := s.C.AddFirewallRule(ctx, groupID, r); err != nil {
		return err
	}
	kept := func(why string) error {
		return &ConflictError{Msg: "The new rule was added, but the old one is still there: " + why + ". Refresh the list and delete the old rule"}
	}
	// The add moved the old rule, and its digest is of the list before the add: read again.
	if rules, err = s.C.ListFirewallRules(ctx, groupID); err != nil {
		return kept("the old rule could not be removed")
	}
	for _, cur := range rules {
		if !sameGroupRule(cur, *old) {
			continue
		}
		if err := s.C.DeleteFirewallRule(ctx, groupID, cur.Pos, cur.Digest); err != nil {
			if strings.Contains(err.Error(), "detected modified configuration") {
				break
			}
			return kept("the old rule could not be removed")
		}
		s.afterRuleGone(ctx, projectID, *old)
		return nil
	}
	return kept("the rules of this security group changed meanwhile")
}

// AttachSecurityGroup references an owned group from a pool VM's firewall and
// switches the VM firewall + its NICs' firewall flag on. The look at the group and the reference are one step under
// the firewall lock, the one a group delete takes: a server never names a group that is gone. When a rule names the
// group's members, the server joins them by its assigned address, and one without such an address (a network with
// DHCP) is refused before anything is written.
func (s *Service) AttachSecurityGroup(ctx context.Context, projectID, serverExtID, groupID string) error {
	return s.fwLocked(ctx, func(ctx context.Context) error { return s.attachGroup(ctx, projectID, serverExtID, groupID) })
}

func (s *Service) attachGroup(ctx context.Context, projectID, serverExtID, groupID string) error {
	g, err := s.ownedGroup(ctx, projectID, groupID)
	if err != nil {
		return err
	}
	if g == nil {
		return fmt.Errorf("pve: group %s not found", groupID)
	}
	if _, name, _ := aliasProject(g.Comment); IsWorkerGroupName(name) {
		return errWorkerGroupOnServer(name)
	}
	vm, err := s.ResolveVM(ctx, projectID, serverExtID)
	if err != nil {
		return err
	}
	if vm == nil {
		return fmt.Errorf("pve: server %s not found", serverExtID)
	}
	// A worker's firewall is the platform's: another group would open it, or stay behind on a VM CAPMOX replaces.
	if IsWorkerVM(vm.Tags) {
		return errWorkerGroups()
	}
	// So is a load balancer's VM: its rules are the listeners' (SetLBRules), and the next push would drop the group.
	// The handler refuses the row first; this holds for every other caller.
	if err := refuseAppliance(vm); err != nil {
		return err
	}
	ctx, release, err := s.lockServerGroups(ctx, vm, 0)
	if err != nil {
		return err
	}
	defer release()
	// The status can lack the gateway's tag, and the group of a gateway is for its public card only.
	current, err := s.C.GetVMConfigCurrent(ctx, vm.Node, vm.VMID)
	if err != nil {
		return err
	}
	if err := sameVM(ctx, vm, current); err != nil {
		return err
	}
	rememberGateway(vm, current)
	set, named, err := s.memberSetOf(ctx, projectID, groupID)
	if err != nil {
		return err
	}
	addr := ""
	if named {
		addrs, err := s.memberAddrs(ctx, projectID)
		if err != nil {
			return err
		}
		if addr = addrs.VM[vm.VMID]; addr == "" {
			_, name, _ := aliasProject(g.Comment)
			return errMemberOnDHCP(vm.Name, name)
		}
	}
	if err := s.C.addServerGroupRule(ctx, vm.Node, vm.VMID, groupID, HasTag(vm.Tags, TagGateway)); err != nil {
		return err
	}
	// Member first, then admitted: a failure here leaves a member the set does not hold yet, which the sync adds.
	// The other order would leave an address admitted as a member of a group its server is not in.
	if named {
		if err := s.addMember(ctx, set, addr); err != nil {
			return err
		}
	}
	if err := s.C.SetVMFirewallOptions(ctx, vm.Node, vm.VMID, map[string]string{"enable": "1"}); err != nil {
		return err
	}
	// NICs must carry firewall=1 or the group filters nothing (honesty over silence).
	cfg, err := s.C.GetVMConfig(ctx, vm.Node, vm.VMID)
	if err != nil {
		return err
	}
	if params := nicFirewallParams(cfg); len(params) > 0 {
		up, err := s.C.SetVMConfig(ctx, vm.Node, vm.VMID, params)
		if err != nil {
			return err
		}
		return s.C.WaitTask(ctx, up)
	}
	return nil
}

// nicKeys returns the VM's netN config keys.
func nicKeys(cfg VMConfig) []string {
	var out []string
	for key := range cfg {
		if strings.HasPrefix(key, "net") {
			if _, err := strconv.Atoi(key[3:]); err == nil {
				out = append(out, key)
			}
		}
	}
	return out
}

// nicWithFirewall sets firewall=1 on a netN value, replacing any firewall=0 (an
// appended duplicate key is rejected by PVE).
func nicWithFirewall(val string) string {
	var out []string
	for _, p := range strings.Split(val, ",") {
		if !strings.HasPrefix(p, "firewall=") {
			out = append(out, p)
		}
	}
	return strings.Join(append(out, "firewall=1"), ",")
}

// nicFirewallParams is the config update that puts firewall=1 on every NIC
// lacking it (empty = nothing to change).
func nicFirewallParams(cfg VMConfig) map[string]string {
	params := map[string]string{}
	for _, key := range nicKeys(cfg) {
		val := cfg.Str(key)
		if val != "" && !strings.Contains(","+val+",", ",firewall=1,") {
			params[key] = nicWithFirewall(val)
		}
	}
	return params
}

// extraNICKeys lists a fresh clone's NICs beyond net0, with their ipconfigN, for
// deletion: create only plugs net0 (a public NIC comes later, through the IPAM).
// A clone inherits the source's NICs AND its firewall ipsets, so a project
// template made from a VM with a public NIC would hand every new server that
// VM's bridge plus an ipfilter allowing its public address — still usable after
// the address is released and reallocated to another tenant.
// Lab-verified (PVE 9.2): qm clone copies the source's firewall config, options, rules and ipsets.
func extraNICKeys(cfg VMConfig) []string {
	var out []string
	for _, key := range nicKeys(cfg) {
		if key == "net0" {
			continue
		}
		out = append(out, key)
		if ip := "ipconfig" + key[3:]; cfg.Str(ip) != "" {
			out = append(out, ip)
		}
	}
	slices.Sort(out)
	return out
}

// nicBridge extracts bridge=<id> from a netN value.
func nicBridge(val string) string {
	for _, p := range strings.Split(val, ",") {
		if b, ok := strings.CutPrefix(p, "bridge="); ok {
			return b
		}
	}
	return ""
}

// vmFirewallOptions is what every platform VM runs with: anti-spoof (ipfilter +
// macfilter); ingress closed except what a security group opens (default-deny
// ingress); DHCP allowed so the SDN dnsmasq lease survives the DROP policy. dhcp=1
// alone is not enough: proxmox-firewall checks the ipfilter set first, so SecureVM
// adds 0.0.0.0 to it for DISCOVER (lab-verified). The outbound policy is not here:
// it is the server's egressPolicy, written by CreateServer and SET_EGRESS_POLICY
// alone (egress.go), and a partial PUT keeps it on every later call (rule A11).
var vmFirewallOptions = map[string]string{
	"enable": "1", "ipfilter": "1", "macfilter": "1", "dhcp": "1",
	"policy_in": "DROP",
}

// applianceFirewallOptions are vmFirewallOptions for a load balancer's appliance (tag pc-lb-<id>): both its NICs have
// addresses the platform assigns (pveBuildServer refuses it a network with DHCP), so it takes no DHCP at all.
var applianceFirewallOptions = map[string]string{
	"enable": "1", "ipfilter": "1", "macfilter": "1", "dhcp": "0",
	"policy_in": "DROP",
}

// SecureVM switches the VM firewall on with anti-spoofing. Every NIC on an SDN
// vnet gets ipfilter-netN = that vnet's subnets. A NIC anywhere else (a template
// or public bridge) gets no set, and PVE treats ipfilter=1 as an EMPTY set per
// NIC, so its IPv4 egress is dropped (lab-verified): fail-closed until the public-IP
// IPAM feeds SetIPFilter the allocated address. An appliance gets no 0.0.0.0 and dhcp=0.
// ponytail: on a DHCP zone the set is the vnet subnet, not the exact lease (PVE's IPAM
// assigns it, not us), so a VM can still spoof a sibling inside its own project subnet;
// a zone without DHCP pins the allocated /32 instead (CreateServer).
// net0 is what the set of net0 holds instead of the subnets: a running server whose address is pinned passes its pin, so
// that its set is as wanted and is not rebuilt. A gateway server's sets are its own (secureGateway).
func (s *Service) SecureVM(ctx context.Context, node string, vmid int, net0 ...string) error {
	cfg, err := s.C.GetVMConfig(ctx, node, vmid)
	if err != nil {
		return err
	}
	if err := refuseMetalPort("", cfg.Str("tags")); err != nil {
		return err
	}
	opts := vmFirewallOptions
	if HasTag(cfg.Str("tags"), TagGateway) {
		if err := s.secureGateway(ctx, node, vmid, cfg); err != nil {
			return err
		}
		return s.C.SetVMFirewallOptions(ctx, node, vmid, opts)
	}
	if LBOfTags(cfg.Str("tags")) != "" {
		opts = applianceFirewallOptions
	}
	vnets, err := s.C.ListSDNVnets(ctx)
	if err != nil {
		return err
	}
	zones, err := s.C.ListSDNZones(ctx)
	if err != nil {
		return err
	}
	dhcpZone := map[string]bool{}
	for _, z := range zones {
		dhcpZone[z.Zone] = z.DHCP != ""
	}
	vnetZone := map[string]string{}
	for _, v := range vnets {
		vnetZone[v.Vnet] = v.Zone
	}
	for _, key := range nicKeys(cfg) {
		if key == "net0" && len(net0) > 0 {
			if err := s.setIPFilter(ctx, node, vmid, key, net0); err != nil {
				return err
			}
			continue
		}
		br := nicBridge(cfg.Str(key))
		zone, isVnet := vnetZone[br]
		if !isVnet {
			continue
		}
		subs, err := s.C.ListSDNSubnets(ctx, br)
		if err != nil {
			return err
		}
		var cidrs []string
		for _, sub := range subs {
			if sub.CIDR != "" {
				cidrs = append(cidrs, sub.CIDR)
			}
		}
		if dhcpZone[zone] && opts["dhcp"] == "1" {
			cidrs = append(cidrs, "0.0.0.0")
		}
		if err := s.setIPFilter(ctx, node, vmid, key, cidrs); err != nil {
			return err
		}
	}
	return s.C.SetVMFirewallOptions(ctx, node, vmid, opts)
}

const ipFilterComment = "proxcloud anti-spoof" // of the sets that the portal made

// SetIPFilter makes the VM's ipfilter-<nic> set hold exactly cidrs (no-op when
// it already does). A changed set is dropped and rebuilt: for that instant the
// NIC is fail-closed, never open.
func (s *Service) SetIPFilter(ctx context.Context, node string, vmid int, nic string, cidrs []string) error {
	if err := s.genericFirewallTarget(ctx, node, vmid); err != nil {
		return err
	}
	return s.setIPFilter(ctx, node, vmid, nic, cidrs)
}

func (s *Service) genericFirewallTarget(ctx context.Context, node string, vmid int) error {
	cfg, err := s.C.GetVMConfigCurrent(ctx, node, vmid)
	if err != nil {
		return err
	}
	return refuseMetalPort("", cfg.Str("tags"))
}

func (s *Service) setIPFilter(ctx context.Context, node string, vmid int, nic string, cidrs []string) error {
	name := "ipfilter-" + nic
	sets, err := s.C.ListVMIPSets(ctx, node, vmid)
	if err != nil {
		return err
	}
	for _, set := range sets {
		if set.Name != name {
			continue
		}
		entries, err := s.C.ListVMIPSetEntries(ctx, node, vmid, name)
		if err != nil {
			return err
		}
		have := make([]string, 0, len(entries))
		for _, e := range entries {
			cidr := e.CIDR
			if e.NoMatch != 0 {
				cidr = "!" + cidr
			}
			have = append(have, cidr)
		}
		want := make([]string, 0, len(cidrs))
		for _, c := range cidrs {
			want = append(want, strings.TrimSuffix(c, "/32")) // PVE stores a host without /32
		}
		slices.Sort(have)
		slices.Sort(want)
		if slices.Equal(have, want) {
			return nil
		}
		if err := s.C.DeleteVMIPSet(ctx, node, vmid, name); err != nil {
			return err
		}
		break
	}
	if err := s.C.CreateVMIPSet(ctx, node, vmid, name, ipFilterComment); err != nil {
		return err
	}
	for _, c := range cidrs {
		if err := s.C.AddVMIPSetEntry(ctx, node, vmid, name, c, false); err != nil {
			return err
		}
	}
	return nil
}

// AddIPFilterEntries adds to the VM's ipfilter-<nic> set the hosts it lacks, making the set when there is none, and
// answers the hosts it holds that are not in hosts. Sets of a load balancer pair change entry by entry and are never
// dropped: an address answers only while it is in both appliances' sets (spike, 2026-11-21), so a dropped and rebuilt
// set would cut every address of the balancer for the time it takes. Entries are host addresses.
func (s *Service) AddIPFilterEntries(ctx context.Context, node string, vmid int, nic string, hosts []string) (extra []string, err error) {
	if err := s.genericFirewallTarget(ctx, node, vmid); err != nil {
		return nil, err
	}
	name := "ipfilter-" + nic
	sets, err := s.C.ListVMIPSets(ctx, node, vmid)
	if err != nil {
		return nil, err
	}
	var have []string
	if slices.ContainsFunc(sets, func(set IPSet) bool { return set.Name == name }) {
		entries, err := s.C.ListVMIPSetEntries(ctx, node, vmid, name)
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			have = append(have, strings.TrimSuffix(e.CIDR, "/32"))
		}
	} else if err := s.C.CreateVMIPSet(ctx, node, vmid, name, ipFilterComment); err != nil {
		return nil, err
	}
	want := make([]string, 0, len(hosts))
	for _, h := range hosts {
		want = append(want, strings.TrimSuffix(h, "/32"))
	}
	for _, h := range want {
		if !slices.Contains(have, h) {
			if err := s.C.AddVMIPSetEntry(ctx, node, vmid, name, h, false); err != nil {
				return nil, err
			}
		}
	}
	for _, h := range have {
		if !slices.Contains(want, h) {
			extra = append(extra, h)
		}
	}
	return extra, nil
}

// RemoveIPFilterEntries takes hosts out of the VM's ipfilter-<nic> set, one entry at a time.
func (s *Service) RemoveIPFilterEntries(ctx context.Context, node string, vmid int, nic string, hosts []string) error {
	if err := s.genericFirewallTarget(ctx, node, vmid); err != nil {
		return err
	}
	for _, h := range hosts {
		if err := s.C.DeleteVMIPSetEntry(ctx, node, vmid, "ipfilter-"+nic, strings.TrimSuffix(h, "/32")); err != nil {
			return err
		}
	}
	return nil
}

// SetIPFilterEntries makes the set hold exactly hosts: AddIPFilterEntries, then the rest removed.
func (s *Service) SetIPFilterEntries(ctx context.Context, node string, vmid int, nic string, hosts []string) error {
	extra, err := s.AddIPFilterEntries(ctx, node, vmid, nic, hosts)
	if err != nil {
		return err
	}
	return s.RemoveIPFilterEntries(ctx, node, vmid, nic, extra)
}

// DefaultSecurityGroupName is the per-project group attached when a server is
// created without an explicit choice.
const DefaultSecurityGroupName = "default"

// SecurityGroupNotFoundError marks a create-time group ref the project doesn't own.
type SecurityGroupNotFoundError struct{ Ref string }

func (e *SecurityGroupNotFoundError) Error() string { return "security group not found: " + e.Ref }

// SecurityGroupInvalidError marks a malformed or forbidden exact group id (securityGroupIds).
type SecurityGroupInvalidError struct{ Msg string }

func (e *SecurityGroupInvalidError) Error() string { return e.Msg }

// defaultGroupRules is the default group (default-deny ingress, open egress):
// ingress from the provider CIDR pool. The cluster isolation rules already drop
// every other tenant's pool traffic, so what is left is the project's own
// networks. No SSH/ICMP from outside.
// ponytail: a pool-sourced packet spoofed onto a PUBLIC bridge also matches;
// its replies route via the vnet so TCP cannot complete. Upgrade: a per-project
// cluster IPSet of the project's subnets as the source.
func defaultGroupRules(cidrPool string) []FirewallRule {
	if cidrPool == "" {
		return nil // no pool → ingress stays fully closed
	}
	return []FirewallRule{{Type: "in", Action: "ACCEPT", Source: cidrPool, Comment: "intra-project (other tenants dropped by the isolation rules)"}}
}

// EnsureDefaultSecurityGroup returns the project's default group, creating it
// with defaultGroupRules when missing. An existing group is left untouched (the
// user may have edited it).
func (s *Service) EnsureDefaultSecurityGroup(ctx context.Context, projectID, cidrPool string) (string, error) {
	if id, err := s.platformGroup(ctx, projectID, DefaultSecurityGroupName, false); err != nil || id != "" {
		return id, err
	}
	return s.ensurePlatformGroup(ctx, projectID, DefaultSecurityGroupName, defaultGroupRules(cidrPool))
}

// buildingGroup before the project alias marks a group whose first rules are not all there yet. It is nobody's group
// until the alias stands alone: no server gets it, the sync does not see it, and the tenant cannot edit it.
const buildingGroup = "building:"

// platformGroup is the id of the group of that name the platform made for the project, "" when there is none. With
// cleanup, which only a holder of the firewall lock may ask for, an unfinished one is deleted.
func (s *Service) platformGroup(ctx context.Context, projectID, name string, cleanup bool) (string, error) {
	groups, err := s.C.ListFirewallGroups(ctx)
	if err != nil {
		return "", err
	}
	alias := OwnershipAlias(projectID, name)
	var id string
	for _, g := range groups {
		switch {
		case g.Comment == alias && id == "":
			id = g.Group
		case cleanup && g.Comment == buildingGroup+alias:
			if err := s.deleteGroupRules(ctx, g.Group); err != nil {
				return "", err
			}
			if err := s.C.DeleteFirewallGroup(ctx, g.Group); err != nil {
				return "", err
			}
		}
	}
	return id, nil
}

// ensurePlatformGroup returns the project's group of that name, and makes it with rules when there is none. The project
// alias goes on last: a holder that loses the lock in between leaves a group nobody uses, which the next one replaces.
func (s *Service) ensurePlatformGroup(ctx context.Context, projectID, name string, rules []FirewallRule) (string, error) {
	var id string
	err := s.fwLocked(ctx, func(ctx context.Context) (err error) {
		if id, err = s.platformGroup(ctx, projectID, name, true); err != nil || id != "" {
			return err
		}
		alias := OwnershipAlias(projectID, name)
		if id, err = s.createGroup(ctx, buildingGroup+alias); err != nil {
			return err
		}
		for i := len(rules) - 1; i >= 0; i-- { // each new rule lands on top
			if err := s.C.AddFirewallRule(ctx, id, rules[i]); err != nil {
				return err
			}
		}
		// PVE's rename to the same id changes just the comment. A lost
		// response may mean it is already published: never undo it here.
		return s.C.post(ctx, "/cluster/firewall/groups", formVals{"group": id, "rename": id, "comment": alias}.values(), nil)
	})
	if err != nil {
		return "", err
	}
	return id, nil
}

// ServerSecurityGroups resolves a server create's group refs (ids or display
// names) to owned group ids; an id wins over another group's display name. No refs → the project's default group.
func (s *Service) ServerSecurityGroups(ctx context.Context, projectID string, refs []string, cidrPool string) ([]string, error) {
	if len(refs) == 0 {
		id, err := s.EnsureDefaultSecurityGroup(ctx, projectID, cidrPool)
		if err != nil {
			return nil, err
		}
		return []string{id}, nil
	}
	groups, err := s.C.ListFirewallGroups(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, ref := range refs {
		found := ""
		for _, g := range groups {
			pid, name, ok := aliasProject(g.Comment)
			if !ok || pid != projectID {
				continue
			}
			if g.Group == ref {
				found = ref
				break
			}
			if name == ref && found == "" {
				found = g.Group
			}
		}
		if found == "" {
			return nil, &SecurityGroupNotFoundError{Ref: ref}
		}
		if !slices.Contains(out, found) {
			out = append(out, found)
		}
	}
	return out, nil
}

// ServerSecurityGroupIDs resolves a server create's exact group ids in projectID. An id must
// be one of this cluster's tenant group ids, owned by the project, and not a Kubernetes
// worker group. Unlike ServerSecurityGroups it never matches a display name and never falls
// back to the default group: an empty, malformed, repeated, missing or foreign id is refused.
func (s *Service) ServerSecurityGroupIDs(ctx context.Context, projectID string, ids []string) ([]string, error) {
	if len(ids) == 0 {
		return nil, &SecurityGroupInvalidError{Msg: "securityGroupIds must be a non-empty array of security group IDs"}
	}
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if !tenantGroupID.MatchString(id) {
			return nil, &SecurityGroupInvalidError{Msg: "securityGroupIds must contain exact security group IDs"}
		}
		if seen[id] {
			return nil, &SecurityGroupInvalidError{Msg: "securityGroupIds must be unique"}
		}
		seen[id] = true
	}
	groups, err := s.C.ListFirewallGroups(ctx)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]FirewallGroup, len(groups))
	ambiguous := map[string]bool{}
	for _, g := range groups {
		if _, dup := byID[g.Group]; dup {
			ambiguous[g.Group] = true // two rows for one id: ownership cannot be proven
			continue
		}
		byID[g.Group] = g
	}
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		g, ok := byID[id]
		if !ok || ambiguous[id] {
			return nil, &SecurityGroupNotFoundError{Ref: id}
		}
		pid, name, owned := aliasProject(g.Comment)
		if !owned || pid != projectID {
			return nil, &SecurityGroupNotFoundError{Ref: id}
		}
		if IsWorkerGroupName(name) {
			return nil, &SecurityGroupInvalidError{Msg: fmt.Sprintf("security group %s is for the worker nodes of a Kubernetes cluster and cannot be attached to a server", id)}
		}
		out = append(out, id)
	}
	return out, nil
}

// errServerGroupsChanged is the refusal of a detach whose server got another firewall rule meanwhile.
func errServerGroupsChanged() error {
	return &ConflictError{Msg: "The security groups of this server have changed. Refresh the list and try again"}
}

// DetachSecurityGroup removes the VM firewall rule referencing the group. A rule is deleted by its position, and a
// position names a rule only for the list it was read from (a group attached meanwhile lands at 0 and shifts the
// rest), so each delete carries that list's digest: Proxmox refuses it when the list changed, and the answer is a
// ConflictError with nothing removed in place of another group's reference.
//
// When a rule names the group's members, the server's address leaves the set first: a server that is out of the
// set but still in the group is shut out, one still in the set after it left the group would be let in.
func (s *Service) DetachSecurityGroup(ctx context.Context, projectID, serverExtID, groupID string) error {
	return s.fwLocked(ctx, func(ctx context.Context) error { return s.detachGroup(ctx, projectID, serverExtID, groupID) })
}

func (s *Service) detachGroup(ctx context.Context, projectID, serverExtID, groupID string) error {
	vm, err := s.ResolveVM(ctx, projectID, serverExtID)
	if err != nil {
		return err
	}
	if vm == nil {
		return fmt.Errorf("pve: server %s not found", serverExtID)
	}
	// A worker keeps its cluster's group. Any other group on it is from before attaching was refused, and may go.
	if IsWorkerVM(vm.Tags) {
		g, err := s.ownedGroup(ctx, projectID, groupID)
		if err != nil {
			return err
		}
		if g == nil {
			return errWorkerGroups()
		}
		if _, name, _ := aliasProject(g.Comment); IsWorkerGroupName(name) {
			return errWorkerGroups()
		}
	}
	ctx, release, err := s.lockServerGroups(ctx, vm, 0)
	if err != nil {
		return err
	}
	defer release()
	if set, named, err := s.memberSetOf(ctx, projectID, groupID); err != nil {
		return err
	} else if named && s.MemberAddrs != nil {
		addrs, err := s.memberAddrs(ctx, projectID)
		if err != nil {
			return err
		}
		if addr := addrs.VM[vm.VMID]; addr != "" {
			if err := s.C.DeleteClusterIPSetEntry(ctx, set, addr); err != nil {
				return err
			}
			// A detach that is refused or fails leaves the server in the group: back into the set with it.
			defer func() {
				if rules, err := s.C.ListVMFirewallRules(ctx, vm.Node, vm.VMID); err == nil && slices.ContainsFunc(rules, func(r FirewallRule) bool { return r.Type == "group" && r.Action == groupID }) {
					_ = s.addMember(ctx, set, addr)
				}
			}()
		}
	}
	base := vmFirewallPath(vm.Node, vm.VMID) + "/rules"
	// One reference is the rule, and each pass removes one or returns. A delete changes the digest, so the list is
	// read again before the next. The bound is for a Proxmox that answers a delete and keeps the rule.
	const passes = 8
	for range passes {
		var rules []FirewallRule
		if err := s.C.get(ctx, base, nil, &rules); err != nil {
			return err
		}
		i := slices.IndexFunc(rules, func(r FirewallRule) bool { return r.Type == "group" && r.Action == groupID })
		if i < 0 {
			return nil
		}
		err := s.C.delete(ctx, base+"/"+itoa0(rules[i].Pos), formVals{"digest": rules[i].Digest}.values(), nil)
		if err != nil && strings.Contains(err.Error(), "detected modified configuration") {
			return errServerGroupsChanged()
		}
		if err != nil {
			return err
		}
	}
	return fmt.Errorf("pve: vm %d still references group %s after %d deletes", vm.VMID, groupID, passes)
}

// VMSecurityGroups lists the group ids a pool VM's firewall references.
func (s *Service) VMSecurityGroups(ctx context.Context, projectID, serverExtID string) ([]string, error) {
	vm, err := s.ResolveVM(ctx, projectID, serverExtID)
	if err != nil {
		return nil, err
	}
	if vm == nil {
		return nil, fmt.Errorf("pve: server %s not found", serverExtID)
	}
	var rules []FirewallRule
	if err := s.C.get(ctx, vmFirewallPath(vm.Node, vm.VMID)+"/rules", nil, &rules); err != nil {
		return nil, err
	}
	out := []string{}
	for _, r := range rules {
		if r.Type == "group" {
			out = append(out, r.Action)
		}
	}
	return out, nil
}

// poolFirewallVMs lists every VM of the project's pool whose firewall may reference a group: servers, images, and
// the clones and holders a server list leaves out (a clone carries its source's rules). One that cannot be read
// refuses, since it may be one of them.
func (s *Service) poolFirewallVMs(ctx context.Context, projectID string) ([]ClusterResource, error) {
	rows, err := s.C.ClusterResources(ctx, "vm")
	if err != nil {
		return nil, err
	}
	pool := s.PoolFor(projectID)
	var out []ClusterResource
	for _, r := range rows {
		if r.Type != "qemu" || r.Pool != pool {
			continue
		}
		if rowUnread(r) {
			return nil, errUnreadVMs()
		}
		out = append(out, r)
	}
	return out, nil
}

// errGroupHeldOutside refuses the delete of a group that a VM outside the project names. It is the operator's to change,
// and its name may be another tenant's: the number tells the operator which it is.
func errGroupHeldOutside(vm ClusterResource) error {
	if vm.Pool == MetalPortPool {
		return conflictf("This security group is in use by a Metal port")
	}
	return conflictf("VM %d, which is not a server of this project, uses a security group of this project. Contact the operator to take the group off that VM first", vm.VMID)
}

// errHostSilent refuses the delete of a group while the rules of a VM cannot be read because its node is away.
func errHostSilent(vmid int) error {
	return conflictf("The host of VM %d does not answer, so its security groups cannot be checked. Try again when it is back", vmid)
}

// vmsNaming answers every VM of the cluster whose firewall names one of groups, in whatever pool it is or in none: the
// firewall of a node stops for all its guests when one of them names a group that is gone (spike V9). pool is where the
// VMs of the groups' owner are. A VM that cannot be read refuses, as it may name one, and a clone that runs from a VM of
// pool does too: the token does not see the new VM before the clone ends (TaskRunning), and it has the rules its source
// had when the clone began. One that was cut off is never seen: refuseCutClones knows it.
//
// The caller holds the firewall lock until the groups are gone; the sandbox pass, whose groups nobody else attaches, holds
// the lock of the sync instead. When nothing is answered, no clone started meanwhile can
// carry a reference: only holders of the lock take references off a VM that can be cloned, so a source that had one when
// the list was read still has it when its rules are read, and would be in the answer. The running clones are
// read before the list, so one that ends in between is in the list.
func (s *Service) vmsNaming(ctx context.Context, pool string, groups map[string]bool) ([]ClusterResource, error) {
	names := func(r FirewallRule) bool { return r.Type == "group" && groups[r.Action] }
	const looks = 5
	var unread error
	for look := range looks {
		if look > 0 && !sleepCtx(ctx, looksPause) { // a VM that moves to another node needs a moment
			return nil, ctx.Err()
		}
		if err := s.noCloneRuns(ctx, pool); err != nil {
			return nil, err
		}
		rows, err := s.C.ClusterResources(ctx, "vm")
		if err != nil {
			return nil, err
		}
		rows = slices.DeleteFunc(rows, func(r ClusterResource) bool { return r.Type != "qemu" })
		if slices.ContainsFunc(rows, func(r ClusterResource) bool { return r.Pool == pool && rowUnread(r) }) {
			return nil, errUnreadVMs()
		}
		// The answer is known without a read, and each read of a dead node waits for it, under locks that others want.
		if i := slices.IndexFunc(rows, func(r ClusterResource) bool { return r.NodeDown }); i >= 0 {
			return nil, errHostSilent(rows[i].VMID)
		}
		var out []ClusterResource
		unread = nil
		again := false
		for i, read := range s.C.vmFirewallRules(ctx, rows) {
			vm := rows[i]
			switch {
			case read.gone: // or it moves and the list lags: only a list without it shows that it names no group
				unread, again = fmt.Errorf("pve: VM %d went while its firewall rules were read", vm.VMID), true
			case IsForbidden(read.err):
				unread, again = read.err, true
			case IsNodeUnreachable(read.err):
				return nil, errHostSilent(vm.VMID)
			case read.err != nil:
				return nil, fmt.Errorf("pve: read the firewall rules of VM %d: %w", vm.VMID, read.err)
			case !slices.ContainsFunc(read.rules, names):
			default:
				out = append(out, vm)
			}
		}
		if !again {
			return out, ctx.Err()
		}
	}
	return nil, errors.Join(conflictf("The servers of the site change too fast to check who uses this security group. Try again"), unread)
}

// noCloneRuns refuses while Proxmox copies a VM of pool.
func (s *Service) noCloneRuns(ctx context.Context, pool string) error {
	rows, err := s.C.ClusterResources(ctx, "vm")
	if err != nil {
		return err
	}
	nodes := map[string]map[string]bool{}
	for _, r := range rows {
		if r.Type != "qemu" || r.Pool != pool {
			continue
		}
		if r.NodeDown {
			return errUnreadVMs()
		}
		if nodes[r.Node] == nil {
			nodes[r.Node] = map[string]bool{}
		}
		nodes[r.Node][strconv.Itoa(r.VMID)] = true
	}
	for node, vmids := range nodes {
		tasks, err := s.C.nodeTasks(ctx, node, formVals{"source": "active", "typefilter": "qmclone", "limit": "0"})
		if err != nil {
			return fmt.Errorf("pve: read the running clones of node %s: %w", node, err)
		}
		for _, t := range tasks {
			if t.EndTime == 0 && t.Type == "qmclone" && vmids[t.ID] {
				return errCloneRuns()
			}
		}
	}
	return nil
}

// groupUsers names every VM of the project's pool whose firewall references the group, and refuses when one outside it
// does. PVE deletes a referenced group without complaint, and the node of a VM left naming it stops applying firewall
// changes (spike V9). With exceptCluster the cluster's own workers do not count: the platform asking before it takes
// the group off them.
func (s *Service) groupUsers(ctx context.Context, projectID, groupID, exceptCluster string) ([]string, error) {
	pool := s.PoolFor(projectID)
	vms, err := s.vmsNaming(ctx, pool, map[string]bool{groupID: true})
	if err != nil {
		return nil, err
	}
	var users []string
	for _, vm := range vms {
		switch {
		case vm.Pool != pool:
			return nil, errGroupHeldOutside(vm)
		case exceptCluster != "" && HasTag(vm.Tags, WorkerTagPrefix+exceptCluster):
		default:
			users = append(users, vm.Name)
		}
	}
	return users, nil
}

// clearVMRules removes every rule of a VM's firewall (bottom-up: positions stay valid).
func (s *Service) clearVMRules(ctx context.Context, node string, vmid int) error {
	base := vmFirewallPath(node, vmid) + "/rules"
	var rules []FirewallRule
	if err := s.C.get(ctx, base, nil, &rules); err != nil {
		return err
	}
	for i := len(rules) - 1; i >= 0; i-- {
		if err := s.C.delete(ctx, base+"/"+strconv.Itoa(rules[i].Pos), nil, nil); err != nil {
			return err
		}
	}
	return nil
}

// listedGroupRule is a group's rule as LIST_RULES shows it. A rule of the API is an enabled ACCEPT with a protocol,
// a destination port or an ICMP type, and a remote, and is listed by those. A rule made in Proxmox can be something
// else, and is listed with what makes it so: listed as a plain allow rule, a DROP would read as an opening and a
// disabled rule as one in force. Each extra key appears only on a rule that has it, so the row of a rule without an
// ICMP type does not change.
//
// A remote that is the member set of one of the project's groups (own) is listed as that group, remote_group_id, and
// the set's name is not shown: it is the portal's bookkeeping, and UPDATE_RULE takes the group back as remoteGroupId.
func listedGroupRule(group string, r FirewallRule, own map[string]string) map[string]any {
	// The remote of an inbound rule is where traffic comes from, of an outbound rule where it goes.
	remote, local := r.Source, r.Dest
	if r.Type == "out" {
		remote, local = r.Dest, r.Source
	}
	direction, ok := map[string]string{"in": "ingress", "out": "egress"}[r.Type]
	if !ok {
		direction = r.Type
	}
	row := map[string]any{
		"id":               SecurityGroupRuleID(group, r),
		"direction":        direction,
		"protocol":         r.Proto,
		"port_range":       r.DPort,
		"remote_ip_prefix": remote,
		"description":      r.Comment,
		"pos":              r.Pos,
	}
	if g := RemoteGroupOf(remote); g != "" {
		if _, owned := own[g]; owned {
			row["remote_ip_prefix"], row["remote_group_id"] = "", g
		}
	}
	if r.Action != "ACCEPT" {
		row["action"] = r.Action
	}
	if r.Enable == 0 {
		row["enabled"] = false
	}
	for k, v := range map[string]string{"macro": r.Macro, "source_port": r.SPort, "local_ip_prefix": local, "icmp_type_name": r.ICMPType} {
		if v != "" {
			row[k] = v
		}
	}
	// The numbers ADD_RULE takes, for the type the API can write; any other is listed by Proxmox's name alone.
	if typ, code, ok := ICMPTypeOf(r.ICMPType); ok && !foreignICMPType(r) {
		row["icmp_type"] = typ
		if code >= 0 {
			row["icmp_code"] = code
		}
	}
	return row
}

// SecurityGroupDescription is the data.securityGroup key of the text a tenant gave a group. Proxmox has one comment
// per group and it holds the ownership alias, so the description lives on the row only: a sync carries it over
// (MergeCached), and a re-read without it would show a group with no description again.
const SecurityGroupDescription = "description"

// CarrySecurityGroupDescription keeps a group row's description over a fresh read of the group.
func CarrySecurityGroupDescription(cached, fresh map[string]any) {
	c, _ := cached["securityGroup"].(map[string]any)
	f, _ := fresh["securityGroup"].(map[string]any)
	if d, _ := c[SecurityGroupDescription].(string); d != "" && f != nil {
		f[SecurityGroupDescription] = d
	}
}

func (p *SecurityGroupSyncProvider) MergeCached(cached, fresh map[string]any) {
	CarrySecurityGroupDescription(cached, fresh)
}

// --- SECURITY_GROUP sync provider ---

type SecurityGroupSyncProvider struct {
	svc       *Service
	region    string
	projectID string
	// namesMembers: the last List saw a rule whose remote is a group's member set (ReconcileMemberSets).
	namesMembers bool
	// Group, when set, limits List to that one group: after a rule write only the group written to is read again.
	// Every rule list read parses the whole firewall file, so a write that re-read every group of its project cost
	// one read per group (spike V8).
	Group string
}

// NamesMembers reports whether the last List saw a rule that allows the members of a group.
func (p *SecurityGroupSyncProvider) NamesMembers() bool { return p.namesMembers }

func (s *Service) SecurityGroupSyncProvider(region, projectID string) *SecurityGroupSyncProvider {
	return &SecurityGroupSyncProvider{svc: s, region: region, projectID: projectID}
}

func (p *SecurityGroupSyncProvider) Type() string          { return cloud.TypeSecurityGroup }
func (p *SecurityGroupSyncProvider) ProjectID() string     { return p.projectID }
func (p *SecurityGroupSyncProvider) CompareKeys() []string { return []string{} }

func (p *SecurityGroupSyncProvider) List(ctx context.Context) ([]cloud.CloudResource, error) {
	groups, err := p.svc.C.ListFirewallGroups(ctx)
	if err != nil {
		return nil, err
	}
	now := nowUTC()
	own := map[string]string{}
	for _, g := range groups {
		if pid, name, ok := aliasProject(g.Comment); ok && pid == p.projectID {
			own[g.Group] = name
		}
	}
	p.namesMembers = false
	var out []cloud.CloudResource
	for _, g := range groups {
		pid, name, ok := aliasProject(g.Comment)
		if !ok || pid != p.projectID || (p.Group != "" && g.Group != p.Group) {
			continue
		}
		// A rule list that cannot be read ends the pass: stored as "no rules", the row would show a group that
		// allows nothing while Proxmox still enforces its rules.
		rs, err := p.svc.C.ListFirewallRules(ctx, g.Group)
		if err != nil {
			return nil, err
		}
		if rs == nil {
			return nil, fmt.Errorf("pve: group %s answered without a rule list", g.Group)
		}
		rules := []any{}
		for _, r := range rs {
			rules = append(rules, listedGroupRule(g.Group, r, own))
			p.namesMembers = p.namesMembers || RemoteGroupOf(ruleRemote(r)) != ""
		}
		out = append(out, cloud.CloudResource{
			ExternalID: g.Group,
			ProjectID:  p.projectID,
			Region:     p.region,
			Type:       cloud.TypeSecurityGroup,
			Data: map[string]any{
				"securityGroup": map[string]any{
					"id": g.Group, "name": name, "description": "",
					"security_group_rules": rules,
				},
			},
			Info: &cloud.Info{UpdatedAt: &now},
		})
	}
	return out, nil
}
