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
