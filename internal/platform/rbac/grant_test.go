package rbac

import (
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func TestGrantBoundaries(t *testing.T) {
	now := time.Unix(123456, 0)
	end := now.Add(time.Minute)
	for _, tc := range []struct {
		name   string
		change func(*Facts)
	}{
		{"other project", func(f *Facts) { f.Project.ID = "other" }},
		{"organization question", func(f *Facts) { f.Project = nil }},
		{"project without organization", func(f *Facts) { f.Project.NoOrganization = true }},
		{"outsider", func(f *Facts) { f.OrgMember = false }},
		{"rejoined", func(f *Facts) { f.MembershipID = "new" }},
		{"missing grant membership", func(f *Facts) { f.Grants[0].MembershipID = "" }},
		{"both memberships empty", func(f *Facts) { f.MembershipID, f.Grants[0].MembershipID = "", "" }},
		{"ends now", func(f *Facts) { f.Now = end }},
		{"ended", func(f *Facts) { f.Now = end.Add(time.Nanosecond) }},
		{"no clock", func(f *Facts) { f.Now = time.Time{} }},
		{"server grant at project", func(f *Facts) { f.Grants[0].ResourceID = "a" }},
		{"project grant at server", func(f *Facts) { f.Resource = "a" }},
		{"another server", func(f *Facts) { f.Resource, f.Grants[0].ResourceID = "a", "b" }},
		{"unknown level", func(f *Facts) { f.Grants[0].Level = "owner" }},
		{"service account", func(f *Facts) {
			f.Project.ServiceAccount = true
			f.Token = &httpx.ProjectToken{ProjectID: "p", MembershipID: "m", Level: "full", ServiceAccount: &httpx.ServiceAccount{Level: "read"}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := Facts{OrgMember: true, MembershipID: "m", Project: &ProjectFacts{ID: "p"}, Now: now,
				Grants: []Grant{{ProjectID: "p", MembershipID: "m", Level: "manage", ExpiresAt: &end}}}
			if d := Decide(f, ProjectCloudResourceManage); !d.Visible || !d.Allowed || d.Code != "" {
				t.Fatalf("valid grant: %+v", d)
			}
			tc.change(&f)
			without := f
			without.Grants = nil
			for _, key := range []string{"", ProjectCloudResourceRead, ProjectCloudResourceManage} {
				if got, want := Decide(f, key), Decide(without, key); !reflect.DeepEqual(got, want) {
					t.Errorf("%q: %+v, want %+v", key, got, want)
				}
			}
		})
	}
	for _, level := range []string{"read", "manage", "full"} {
		f := Facts{OrgMember: true, MembershipID: "m", Project: &ProjectFacts{ID: "p"},
			Token:  &httpx.ProjectToken{ProjectID: "p", MembershipID: "m", Level: level, ReadRequest: true},
			Grants: []Grant{{MembershipID: "m", Level: "manage"}}}
		for _, key := range []string{ProjectCloudResourceRead, ProjectCloudResourceManage} {
			if d := Decide(f, key); d.Visible || d.Allowed {
				t.Errorf("%s token reached the project by grant for %s: %+v", level, key, d)
			}
		}
	}
}

func TestGrantDoesNotActivateMemberWildcard(t *testing.T) {
	f := person{orgMember: true, role: RoleMember}.facts(true)
	f.MembershipID = "m"
	f.Grants = []Grant{{MembershipID: "m", Level: "read"}}
	for _, f.Resource = range []string{"", "server"} {
		f.Grants[0].ResourceID = f.Resource
		if d := Decide(f, ProjectCloudResourceRead); !d.Visible || !d.Allowed || d.Role != "read" || d.Via != ViaGrant {
			t.Errorf("read: %+v", d)
		}
		for _, key := range []string{ProjectCloudResourceManage, ProjectCloudResourceAPIAcc, ServerPower} {
			d := Decide(f, key)
			if !d.Visible || d.Allowed || d.Code != CodePermissionMissing {
				t.Errorf("%s: %+v", key, d)
			}
		}
		for _, key := range []string{"", "vault:*", VaultRead, ProjectUpdate, IAMManage, ProjectManageMembers} {
			if d := Decide(f, key); d.Visible || d.Allowed || d.Code != CodeNotMember {
				t.Errorf("%q: %+v", key, d)
			}
		}
	}
	// The refusal names the grant but still checks who can change the organization role.
	f.Role, f.Patterns = "CLOSER", []string{OrganizationDelete}
	r := Decide(f, ServerPower).Refusal(ServerPower, nil, &Place{ID: "o"})
	if r.Role != "read" || r.RoleIn != ViaGrant || !slices.Equal(r.GrantedBy, []string{RoleOwner}) {
		t.Errorf("refusal: %+v", r)
	}
}

func TestGrantsAddOnlyTheirKeys(t *testing.T) {
	if slices.Contains(AllPermissions, ServerPower) || slices.Contains(ExpandPatterns([]string{"project:*"}), ServerPower) {
		t.Fatal("server power is not a role permission")
	}
	keys := append([]string{"", ServerPower, "project:cloud_resource:unknown"}, AllPermissions...)
	roles := []person{{role: "CUSTOM", custom: []string{ProjectManageMembers, ProjectCloudResourceRead}}}
	for role := range staticRolePermissions {
		roles = append(roles, person{role: role})
	}
	for level, want := range map[string][]string{
		"read": {ProjectCloudResourceRead}, "manage": {ProjectCloudResourceRead, ProjectCloudResourceManage},
		"full":    {ProjectCloudResourceRead, ProjectCloudResourceManage, ProjectCloudResourceAPIAcc},
		"operate": {ProjectCloudResourceRead, ServerPower},
		"metrics": nil, // a level of tokens alone
	} {
		if got := GrantPermissions(level); !slices.Equal(got, want) {
			t.Fatalf("%s: %v, want %v", level, got, want)
		}
		for _, who := range roles {
			who.orgMember = true
			for _, who.projectRole = range []string{"", RoleMember, RoleOwner} {
				f := who.facts(true)
				f.Project.ID, f.MembershipID = "p", "m"
				if level == "operate" {
					f.Resource = "server"
				}
				with := f
				with.Grants = []Grant{{MembershipID: "m", Level: level, ProjectID: "p", ResourceID: f.Resource}}
				for _, key := range keys {
					before, got := Decide(f, key), Decide(with, key)
					grantable := key == ServerPower || slices.Contains(TokenPermissions("full"), key)
					if GrantKey(key) != grantable || got.Allowed != (before.Allowed || slices.Contains(want, key)) ||
						got.Visible != (before.Visible || grantable && want != nil) || (!grantable || before.Allowed) && !reflect.DeepEqual(before, got) {
						t.Fatalf("%+v, grant %s, %q: before %+v, got %+v", who, level, key, before, got)
					}
				}
			}
		}
	}
}
