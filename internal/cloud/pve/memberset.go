package pve

// memberset.go — a rule whose remote is a security group: "allow traffic from the servers of group app".
//
// Proxmox has no such rule. The group's members are kept in a cluster IP set, "<group id>-m" with the comment
// "st:<project>:members:<group name>", and the rule's remote is "+dc/<set>". The set's name is always derived from a
// group of the project that was looked up in Proxmox: no text of a request becomes a set name.
//
// A member is a server whose firewall references the group, and it is in the set by the private address the platform
// assigned to it (a network without DHCP: there the server's own filter pins it to that address). On a network with
// DHCP the address is Proxmox's to give and a neighbour can send from it (lab, 2026-11-30: 40 of 40), so such a
// server is no member a set can hold, and what would need it is refused.
//
// What the lab showed about a reference that dangles (same run), and what follows here:
//   - A rule that names a missing set matches nothing and every other rule goes on working. So the order is set
//     before rule and rule before set, and a slip costs one rule.
//   - A server that names a missing GROUP stops every firewall update on its node, silently. So a group is deleted
//     only under the lock every attach takes, after a read that shows no server names it.

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
)

// MemberAddrs is what the portal's allocation rows say about a project: Proxmox does not know which address is whose.
type MemberAddrs struct {
	// VM is the private address the platform assigned to a server's first NIC, by vmid. A server on a network with
	// DHCP has none.
	VM map[int]string
	// Workers are the addresses reserved for the workers of a cluster, by cluster id.
	Workers map[string][]string
}

const (
	memberSetSuffix  = "-m"
	memberSetPrefix  = "+dc/"
	memberSetComment = "members:"

	firewallLockLease = time.Minute
	firewallLockWait  = 30 * time.Second
)

// MemberSetName is the cluster IP set that holds a group's members.
func MemberSetName(groupID string) string { return groupID + memberSetSuffix }

// RemoteGroupRef is the remote of a rule that allows the members of a group. SGAddRule and SGReplaceRule look the
// group up and make its set before they write such a rule.
func RemoteGroupRef(groupID string) string { return memberSetPrefix + MemberSetName(groupID) }

// RemoteGroupOf is the group a rule's remote names when it is a member set, "" for any other remote.
func RemoteGroupOf(remote string) string {
	name, ok := strings.CutPrefix(remote, memberSetPrefix)
	if !ok || !strings.HasSuffix(name, memberSetSuffix) {
		return ""
	}
	return strings.TrimSuffix(name, memberSetSuffix)
}

// ruleRemote is the far side of a group rule: where an inbound rule's traffic comes from, where an outbound one's goes.
func ruleRemote(r FirewallRule) string {
	if r.Type == "out" {
		return r.Dest
	}
	return r.Source
}

type fwLockHeld struct{}

// ErrFirewallLockBusy is fwLocked's refusal: the provider's firewall lock stayed with another writer for the whole
// wait, so fn was not called. From a call that is not inside another fwLocked, nothing of that call's work ran.
var ErrFirewallLockBusy = &ConflictError{Msg: "Another firewall change is running. Try again in a moment"}

// Standalone tools and tests have no database: one slot per endpoint list and lock name in this process.
var groupLocks sync.Map

// fwLocked runs fn as the provider's one security group writer. Nested calls share the lock. A lock that stays busy
// is "try again", never the tenant's fault.
func (s *Service) fwLocked(ctx context.Context, fn func(ctx context.Context) error) error {
	if ctx.Value(fwLockHeld{}) != nil {
		return fn(ctx)
	}
	work, release, acquired, err := s.takeWorkLock(ctx, "pve-firewall-"+s.ServiceID, firewallLockWait)
	if err != nil {
		return err
	}
	if !acquired {
		return ErrFirewallLockBusy
	}
	defer release()
	if err := fn(context.WithValue(work, fwLockHeld{}, true)); err != nil {
		return err
	}
	return work.Err()
}

// Use a process lock only when no shared lock or database was supplied.
func (s *Service) takeWorkLock(ctx context.Context, name string, wait time.Duration) (work context.Context, release func(), acquired bool, err error) {
	if s.FirewallLock != nil {
		return s.FirewallLock(ctx, name, firewallLockLease, wait)
	}
	if s.WorkLocks != nil {
		return lock.New(s.WorkLocks).HoldWork(ctx, name, firewallLockLease, wait)
	}
	v, _ := groupLocks.LoadOrStore(strings.Join(s.C.bases, "|")+"|"+name, make(chan struct{}, 1))
	slot := v.(chan struct{})
	release = func() { <-slot }
	select {
	case slot <- struct{}{}:
		return ctx, release, true, nil
	default:
	}
	select {
	case slot <- struct{}{}:
		return ctx, release, true, nil
	case <-ctx.Done():
		return nil, nil, false, ctx.Err()
	case <-time.After(wait):
		return nil, nil, false, nil
	}
}

// lockServerGroups keeps the groups a server is in for one caller: a restore holds it from before it reads them until it
// has set them again, an attach or detach for its writes. Those two take it inside the firewall lock and never wait for
// it (wait 0), because a restore takes the firewall lock while it holds this one.
func (s *Service) lockServerGroups(ctx context.Context, vm *ClusterResource, wait time.Duration) (work context.Context, release func(), err error) {
	work, release, acquired, err := s.takeWorkLock(ctx, "pve-server-groups-"+s.ServiceID+"-"+itoa(vm.VMID), wait)
	if err == nil && !acquired {
		err = conflictf("Server %s is being restored right now. Try again when it has finished", vm.Name)
	}
	return work, release, err
}

// projectGroups lists the groups a project owns, by id, with their display names.
func (s *Service) projectGroups(ctx context.Context, projectID string) (map[string]string, error) {
	groups, err := s.C.ListFirewallGroups(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, g := range groups {
		if pid, name, ok := aliasProject(g.Comment); ok && pid == projectID {
			out[g.Group] = name
		}
	}
	return out, nil
}

// projectMemberSets lists the member sets of a project's groups, by the comment the portal gave them.
func (s *Service) projectMemberSets(ctx context.Context, projectID string) ([]string, error) {
	sets, err := s.C.ListClusterIPSets(ctx)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, set := range sets {
		if strings.HasPrefix(set.Comment, OwnershipAlias(projectID, memberSetComment)) && strings.HasSuffix(set.Name, memberSetSuffix) {
			out = append(out, set.Name)
		}
	}
	return out, nil
}

// namingRule is a rule whose remote is a group's member set.
type namingRule struct {
	Group string // the group the rule is in
	Rule  FirewallRule
}

// namedGroups reads every rule of the project's groups and answers, per group, the rules that name its member set.
// A rule list that cannot be read is an error: "no rule names it" must never come from a read that failed.
func (s *Service) namedGroups(ctx context.Context, groups map[string]string) (map[string][]namingRule, error) {
	named := map[string][]namingRule{}
	for id := range groups {
		rules, err := s.C.ListFirewallRules(ctx, id)
		if err != nil {
			return nil, err
		}
		for _, r := range rules {
			if g := RemoteGroupOf(ruleRemote(r)); g != "" {
				named[g] = append(named[g], namingRule{Group: id, Rule: r})
			}
		}
	}
	return named, nil
}

// groupRefs reads every server's rule list and answers which servers reference which group. With one server unread
// there is no answer: a set made from part of the members would shut the others out, and one emptied from it too.
func (s *Service) groupRefs(ctx context.Context, projectID string) (map[string][]ClusterResource, error) {
	vms, _, unread, err := s.poolVMs(ctx, projectID)
	if err != nil {
		return nil, err
	}
	if len(unread) > 0 {
		return nil, errUnreadVMs()
	}
	refs := map[string][]ClusterResource{}
	for _, vm := range vms {
		rules, err := s.C.ListVMFirewallRules(ctx, vm.Node, vm.VMID)
		if err != nil {
			return nil, err
		}
		for _, r := range rules {
			if r.Type == "group" && !slices.ContainsFunc(refs[r.Action], func(have ClusterResource) bool { return have.VMID == vm.VMID }) {
				refs[r.Action] = append(refs[r.Action], vm)
			}
		}
	}
	return refs, nil
}

// membersOf is the set a group's members make: the assigned address of every server that references it, and for a
// cluster's group the addresses reserved for its workers (a worker is in by that reservation, not by its VM).
// without is a member that has no assigned address, so one the set cannot hold.
func membersOf(name string, refs []ClusterResource, addrs MemberAddrs) (want []string, without *ClusterResource) {
	cluster, isWorkerGroup := WorkerGroupCluster(name)
	if isWorkerGroup {
		want = append(want, addrs.Workers[cluster]...)
	}
	for i, vm := range refs {
		if isWorkerGroup && HasTag(vm.Tags, WorkerTagPrefix+cluster) {
			continue
		}
		if addr := addrs.VM[vm.VMID]; addr != "" {
			want = append(want, addr)
		} else if without == nil {
			without = &refs[i]
		}
	}
	slices.Sort(want)
	return slices.Compact(want), without
}

// errMemberOnDHCP refuses what would need a member the set cannot hold.
func errMemberOnDHCP(server, group string) error {
	return conflictf("Server %s uses security group %s and is on a network with DHCP. A rule can allow the members of a group only while all of them are on networks whose addresses the platform assigns (networks without DHCP)", server, group)
}

func (s *Service) memberAddrs(ctx context.Context, projectID string) (MemberAddrs, error) {
	if s.MemberAddrs == nil {
		return MemberAddrs{}, fmt.Errorf("pve: the addresses of project %s are not known here, so no rule by group can be written", projectID)
	}
	return s.MemberAddrs(ctx, projectID)
}

// syncMemberSet makes the set hold exactly want, one entry at a time: stale addresses out first, then the missing
// ones in. The set is never dropped and rebuilt, which would shut every member out for the time it takes.
func (s *Service) syncMemberSet(ctx context.Context, set, comment string, want []string, exists bool) error {
	if !exists {
		if err := s.C.CreateClusterIPSet(ctx, set, comment); err != nil {
			return err
		}
	}
	entries, err := s.C.ListClusterIPSetEntries(ctx, set)
	if err != nil {
		return err
	}
	have := make([]string, 0, len(entries))
	for _, e := range entries {
		have = append(have, strings.TrimSuffix(e.CIDR, "/32"))
	}
	for _, h := range have {
		if !slices.Contains(want, h) {
			if err := s.C.DeleteClusterIPSetEntry(ctx, set, h); err != nil {
				return err
			}
		}
	}
	for _, w := range want {
		if !slices.Contains(have, w) {
			if err := s.C.AddClusterIPSetEntry(ctx, set, w, false); err != nil {
				return err
			}
		}
	}
	return nil
}

// ensureRuleRemote runs before a group rule is written. A rule whose remote is a group gets that group's set made
// and filled first: the group must be the project's (SecurityGroupNotFoundError otherwise, also for another
// project's group), and every member must be one the set can hold. An error means no rule is written: a remote that
// cannot be resolved is a refusal, never "from anywhere". The caller holds the lock.
func (s *Service) ensureRuleRemote(ctx context.Context, projectID string, r FirewallRule) error {
	remote := RemoteGroupOf(ruleRemote(r))
	if remote == "" {
		return nil
	}
	groups, err := s.projectGroups(ctx, projectID)
	if err != nil {
		return err
	}
	name, owned := groups[remote]
	if !owned {
		return &SecurityGroupNotFoundError{Ref: remote}
	}
	addrs, err := s.memberAddrs(ctx, projectID)
	if err != nil {
		return err
	}
	refs, err := s.groupRefs(ctx, projectID)
	if err != nil {
		return err
	}
	want, without := membersOf(name, refs[remote], addrs)
	if without != nil {
		return errMemberOnDHCP(without.Name, name)
	}
	sets, err := s.projectMemberSets(ctx, projectID)
	if err != nil {
		return err
	}
	set := MemberSetName(remote)
	return s.syncMemberSet(ctx, set, OwnershipAlias(projectID, memberSetComment+name), want, slices.Contains(sets, set))
}

// memberSetOf answers whether a rule names the group's members (its set exists). The caller holds the lock.
func (s *Service) memberSetOf(ctx context.Context, projectID, groupID string) (set string, exists bool, err error) {
	sets, err := s.projectMemberSets(ctx, projectID)
	if err != nil {
		return "", false, err
	}
	set = MemberSetName(groupID)
	return set, slices.Contains(sets, set), nil
}

// addMember puts one address into a set that exists (a server joined the group). Already there is success.
func (s *Service) addMember(ctx context.Context, set, addr string) error {
	entries, err := s.C.ListClusterIPSetEntries(ctx, set)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(entries, func(e IPSet) bool { return strings.TrimSuffix(e.CIDR, "/32") == addr }) {
		return nil
	}
	return s.C.AddClusterIPSetEntry(ctx, set, addr, false)
}

// dropUnnamedMemberSets deletes the project's member sets that no rule names any more. It runs after the rule is
// gone (rule before set), and deletes nothing unless every rule list was read.
func (s *Service) dropUnnamedMemberSets(ctx context.Context, projectID string) error {
	sets, err := s.projectMemberSets(ctx, projectID)
	if err != nil || len(sets) == 0 {
		return err
	}
	groups, err := s.projectGroups(ctx, projectID)
	if err != nil {
		return err
	}
	named, err := s.namedGroups(ctx, groups)
	if err != nil {
		return err
	}
	for _, set := range sets {
		if len(named[strings.TrimSuffix(set, memberSetSuffix)]) == 0 {
			if err := s.C.DeleteClusterIPSet(ctx, set); err != nil {
				return err
			}
		}
	}
	return nil
}

// RemoveMemberAddresses takes addresses out of every member set of the project. The allocation store calls it before
// an address goes back to the pool: the next server to get the address must not be let in as the old one. A project
// without member sets costs one read and no lock.
func (s *Service) RemoveMemberAddresses(ctx context.Context, projectID string, addrs []string) error {
	if sets, err := s.projectMemberSets(ctx, projectID); err != nil || len(sets) == 0 {
		return err
	}
	return s.fwLocked(ctx, func(ctx context.Context) error {
		sets, err := s.projectMemberSets(ctx, projectID)
		if err != nil {
			return err
		}
		for _, set := range sets {
			entries, err := s.C.ListClusterIPSetEntries(ctx, set)
			if err != nil {
				return err
			}
			for _, e := range entries {
				if host := strings.TrimSuffix(e.CIDR, "/32"); slices.Contains(addrs, host) {
					if err := s.C.DeleteClusterIPSetEntry(ctx, set, host); err != nil {
						return err
					}
				}
			}
		}
		return nil
	})
}

// ReconcileMemberSets is the provider sync's pass over one project: every group a rule names has its set, holding
// exactly its members, and a set no rule names is deleted. It repairs what an attach, a detach or a delete left
// half done, and a set deleted by hand. namesMembers is what the pass's read of the rule lists saw
// (SecurityGroupSyncProvider.NamesMembers): a project with no such rule and no set costs one read and no lock.
// Nothing is written from an incomplete read: with one server or one rule list unread the pass ends with the error.
// A member without an assigned address (it joined before a rule named the group could be refused, or its row is
// gone) is left out of the set, which is the closed side.
// ponytail: the cluster's set list is read once per project and pass. One read per provider and pass, handed in,
// when a site has enough projects for that to show.
func (s *Service) ReconcileMemberSets(ctx context.Context, projectID string, namesMembers bool) error {
	if !namesMembers {
		if sets, err := s.projectMemberSets(ctx, projectID); err != nil || len(sets) == 0 {
			return err
		}
	}
	return s.fwLocked(ctx, func(ctx context.Context) error {
		groups, err := s.projectGroups(ctx, projectID)
		if err != nil {
			return err
		}
		named, err := s.namedGroups(ctx, groups)
		if err != nil {
			return err
		}
		sets, err := s.projectMemberSets(ctx, projectID)
		if err != nil {
			return err
		}
		addrs, err := s.memberAddrs(ctx, projectID)
		if err != nil {
			return err
		}
		refs, err := s.groupRefs(ctx, projectID)
		if err != nil {
			return err
		}
		for id := range named {
			name, owned := groups[id]
			if !owned {
				continue // a rule made in Proxmox that names something else: not the portal's to make
			}
			want, _ := membersOf(name, refs[id], addrs)
			set := MemberSetName(id)
			if err := s.syncMemberSet(ctx, set, OwnershipAlias(projectID, memberSetComment+name), want, slices.Contains(sets, set)); err != nil {
				return err
			}
		}
		for _, set := range sets {
			if len(named[strings.TrimSuffix(set, memberSetSuffix)]) == 0 {
				if err := s.C.DeleteClusterIPSet(ctx, set); err != nil {
					return err
				}
			}
		}
		return nil
	})
}
