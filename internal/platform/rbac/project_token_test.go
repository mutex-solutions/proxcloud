package rbac

import (
	"slices"
	"testing"

	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func TestProjectTokenCeiling(t *testing.T) {
	read, manage, api := ProjectCloudResourceRead, ProjectCloudResourceManage, ProjectCloudResourceAPIAcc
	for level, keys := range map[string][]string{"read": {read}, "manage": {read, manage}, "full": {read, manage, api}, "": {}, "other": {}} {
		for _, k := range append([]string{"", "future"}, AllPermissions...) {
			token := &httpx.ProjectToken{ProjectID: "a", Level: level, ReadRequest: true}
			f := Facts{OrgMember: true, Role: RoleOwner, Patterns: []string{"*"}, Token: token}
			if d := Decide(f, k); d.Allowed || d.Visible || d.WithinToken {
				t.Fatalf("%s opens organization: %+v", level, d)
			}
			f.Project = &ProjectFacts{ID: "b", Owner: true, Member: true}
			if d := Decide(f, k); d.Allowed || d.Visible || d.WithinToken || d.Code != CodeNotMember {
				t.Fatalf("%s sees other project: %+v", level, d)
			}
			f.Project.ID = "a"
			want := slices.Contains(keys, k)
			if d := Decide(f, k); d.Allowed != want || d.WithinToken != want || k == "" && d.Visible {
				t.Fatalf("%s, %q: %+v", level, k, d)
			}
			token.ReadRequest = false
			if d := Decide(f, k); d.Allowed != (want && level != "read") {
				t.Fatalf("write %s, %q: %+v", level, k, d)
			}
			token.ReadRequest = true
			f.Project.Owner = false
			f.Patterns = nil
			if Decide(f, k).Allowed {
				t.Fatal("token supplied a missing right")
			}
			f.Role, f.Patterns, f.Project.Member = RoleMember, []string{"*"}, false
			if Decide(f, k).Allowed {
				t.Fatal("token supplied a missing membership")
			}
		}
	}
}

func TestMetricsTokenCeiling(t *testing.T) {
	token := &httpx.ProjectToken{ProjectID: "p", Level: "metrics", ReadRequest: true}
	f := Facts{OrgMember: true, Role: RoleOwner, Patterns: []string{"*"}, Project: &ProjectFacts{ID: "p"}, Token: token}
	if d := Decide(f, ProjectCloudResourceRead); d.Allowed || d.WithinToken {
		t.Fatal("ordinary read passed the scrape ceiling")
	}
	token.ScrapeRequest = true
	for _, key := range AllPermissions {
		if Decide(f, key).Allowed != (key == ProjectCloudResourceRead) {
			t.Errorf("wrong grant for %s", key)
		}
	}
	f.Project.ID = "other"
	if d := Decide(f, ProjectCloudResourceRead); d.Allowed || d.Code != CodeNotMember {
		t.Fatal("scrape reached another project")
	}
}

func TestServiceAccountHasOnlyItsOwnGrant(t *testing.T) {
	token := &httpx.ProjectToken{ProjectID: "p", Level: "full", ServiceAccount: &httpx.ServiceAccount{ID: "machine", Level: "read"}}
	// Even a matching human owner entry cannot supply a missing account or grant.
	f := Facts{OrgMember: true, Role: RoleOwner, Patterns: []string{"*"}, Project: &ProjectFacts{ID: "p", Member: true, Owner: true}, Token: token}
	if d := Decide(f, ProjectCloudResourceRead); d.Visible || d.Allowed {
		t.Fatal("fell back to a human owner")
	}
	f.Project.ServiceAccount = true
	for _, key := range AllPermissions {
		if got := Decide(f, key).Allowed; got != (key == ProjectCloudResourceRead) {
			t.Errorf("read account, full token: %s = %t", key, got)
		}
	}
	token.ServiceAccount.Level, token.Level, token.ReadRequest = "full", "read", true
	if Decide(f, ProjectCloudResourceManage).Allowed || !Decide(f, ProjectCloudResourceRead).Allowed {
		t.Fatal("lost token ceiling")
	}
	token.ReadRequest = false
	if Decide(f, ProjectCloudResourceRead).Allowed {
		t.Fatal("read token on a write")
	}
}

// Somebody who left and came back has a new membership: a token of the earlier one stays dead.
func TestTokenOfAnEarlierMembership(t *testing.T) {
	token := &httpx.ProjectToken{ProjectID: "a", Level: "full", ReadRequest: true, MembershipID: "old"}
	for _, noOrg := range []bool{false, true} {
		f := Facts{OrgMember: !noOrg, MembershipID: "old", Role: RoleOwner, Patterns: []string{"*"}, Token: token,
			Project: &ProjectFacts{ID: "a", Member: true, Owner: true, NoOrganization: noOrg}}
		if d := Decide(f, ProjectCloudResourceRead); !d.Allowed {
			t.Fatalf("no organization %v: the token of this membership is refused: %+v", noOrg, d)
		}
		f.MembershipID = "new"
		if d := Decide(f, ProjectCloudResourceRead); d.Allowed || d.Visible || d.Code != CodeNotMember {
			t.Fatalf("no organization %v: the token of an earlier membership works: %+v", noOrg, d)
		}
	}
}
