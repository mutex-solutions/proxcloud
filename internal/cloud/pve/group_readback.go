package pve

import "context"

// ReadGroupRules is a read-only detail projection, not a cache refresh. The
// ownership alias must agree on both sides of the rule read. Never return an
// empty list for a missing group, an unreadable list or a lossy projection.
func (s *Service) ReadGroupRules(ctx context.Context, project, group, name string) ([]any, bool) {
	if s == nil || s.C == nil || project == "" || name == "" || !tenantGroupID.MatchString(group) {
		return nil, false
	}
	owned := func() (map[string]string, bool) {
		groups, err := s.C.ListFirewallGroups(ctx)
		if err != nil {
			return nil, false
		}
		seen := make(map[string]bool, len(groups))
		own := make(map[string]string)
		for _, g := range groups {
			if g.Group == "" || seen[g.Group] {
				return nil, false
			}
			seen[g.Group] = true
			if pid, display, ok := aliasProject(g.Comment); ok && pid == project {
				own[g.Group] = display
			}
		}
		return own, own[group] == name
	}
	before, ok := owned()
	if !ok {
		return nil, false
	}
	rules, err := s.C.ListFirewallRules(ctx, group)
	if err != nil || rules == nil {
		return nil, false
	}
	after, ok := owned()
	if !ok || ctx.Err() != nil {
		return nil, false
	}
	result := make([]any, len(rules))
	for _, rule := range rules {
		// The normal list format cannot represent an interface constraint.
		if rule.Iface != "" || rule.Type == "" || rule.Action == "" || rule.Pos < 0 || rule.Pos >= len(result) || result[rule.Pos] != nil {
			return nil, false
		}
		if remote := RemoteGroupOf(ruleRemote(rule)); remote != "" && (before[remote] == "" || before[remote] != after[remote]) {
			return nil, false
		}
		result[rule.Pos] = listedGroupRule(group, rule, after)
	}
	return result, true
}
