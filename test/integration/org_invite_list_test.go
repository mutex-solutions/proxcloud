//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

type listedInvite struct {
	ID         string   `json:"id"`
	Email      string   `json:"email"`
	Role       string   `json:"role"`
	ProjectIDs []string `json:"projectIds"`
	InvitedBy  string   `json:"invitedBy"`
	InviteURL  string   `json:"inviteUrl"`
}

// orgInvites is GET /organizations/{orgID}/invites as sub, by address.
func (f *authzFixture) orgInvites(sub, orgID string) map[string]listedInvite {
	f.t.Helper()
	code, body := f.do(sub, http.MethodGet, "/organizations/"+orgID+"/invites", "")
	var env struct {
		Data []listedInvite `json:"data"`
	}
	if code != http.StatusOK || json.Unmarshal([]byte(body), &env) != nil {
		f.t.Fatalf("invites of %s as %s: %d %s", orgID, sub, code, body)
	}
	out := map[string]listedInvite{}
	for _, inv := range env.Data {
		out[inv.Email] = inv
	}
	return out
}

// T5 of v0.15.0: members managers list and revoke an organization's pending invitations.
func TestOrganizationInvitationsListAndRevoke(t *testing.T) {
	f := newAuthzFixture(t)
	o := f.org("acme", map[string]string{"owner": rbac.RoleOwner, "admin": rbac.RoleAdmin, "member": rbac.RoleMember})
	o2 := f.org("other", map[string]string{"owner2": rbac.RoleOwner})
	f.person("kate", "lee")
	p, err := f.projects.Insert(context.Background(), &project.Project{Name: "p", Status: project.StatusEnabled, OrganizationID: o})
	if err != nil {
		t.Fatal(err)
	}
	f.want("owner", http.MethodPost, "/organizations/"+o+"/member", `{"email":"kate@example.invalid","role":"MEMBER","projectIds":["`+p.ID+`"]}`, http.StatusAccepted)
	f.want("owner", http.MethodPost, "/organizations/"+o+"/member", `{"email":"boss@example.invalid","role":"OWNER"}`, http.StatusAccepted)
	f.want("owner2", http.MethodPost, "/organizations/"+o2+"/member", `{"email":"lee@example.invalid","role":"MEMBER"}`, http.StatusAccepted)
	list := "/organizations/" + o + "/invites"

	t.Run("the list holds the organization's invitations only", func(t *testing.T) {
		got := f.orgInvites("owner", o)
		kate, boss := got["kate@example.invalid"], got["boss@example.invalid"]
		if len(got) != 2 || kate.Role != rbac.RoleMember || boss.Role != rbac.RoleOwner {
			t.Fatalf("invites of acme: %+v", got)
		}
		if !slices.Equal(kate.ProjectIDs, []string{p.ID}) || boss.ProjectIDs != nil || kate.InvitedBy != "owner" {
			t.Fatalf("kate %+v, boss %+v", kate, boss)
		}
		if !strings.HasSuffix(kate.InviteURL, "invite-token="+f.inviteToken("kate", o)) {
			t.Fatalf("kate's link %q", kate.InviteURL)
		}
		if other := f.orgInvites("owner2", o2); len(other) != 1 || other["lee@example.invalid"].ID == "" {
			t.Fatalf("invites of other: %+v", other)
		}
	})

	t.Run("the list is not stored by a cache", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, list, nil)
		req = req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{Sub: "owner"}))
		w := httptest.NewRecorder()
		f.router.ServeHTTP(w, req)
		if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("list: %d Cache-Control %q", w.Code, w.Header().Get("Cache-Control"))
		}
	})

	t.Run("listing and revoking take organization:manage_members", func(t *testing.T) {
		kate := f.orgInvites("owner", o)["kate@example.invalid"]
		if got := f.orgInvites("admin", o); len(got) != 2 {
			t.Fatalf("an admin lists %+v", got)
		}
		f.want("member", http.MethodGet, list, "", http.StatusForbidden)
		f.want("member", http.MethodDelete, list+"/"+kate.ID, "", http.StatusForbidden)
		f.want("owner2", http.MethodGet, list, "", http.StatusBadRequest) // not in the organization
		f.want("owner2", http.MethodDelete, list+"/"+kate.ID, "", http.StatusBadRequest)
		// Another organization's path does not reach this organization's invitation.
		f.want("owner2", http.MethodDelete, "/organizations/"+o2+"/invites/"+kate.ID, "", http.StatusNotFound)
		// Nobody revokes an invitation to a role above their own, as nobody removes such a member.
		f.want("admin", http.MethodDelete, list+"/"+f.orgInvites("owner", o)["boss@example.invalid"].ID, "", http.StatusForbidden)
		if got := f.orgInvites("owner", o); len(got) != 2 {
			t.Fatalf("a refused revoke removed an invitation: %+v", got)
		}
	})

	t.Run("a revoked token admits nobody", func(t *testing.T) {
		token := f.inviteToken("kate", o)
		f.want("admin", http.MethodDelete, list+"/"+f.orgInvites("owner", o)["kate@example.invalid"].ID, "", http.StatusOK)
		if got := f.orgInvites("owner", o); len(got) != 1 || got["kate@example.invalid"].ID != "" {
			t.Fatalf("after the revoke: %+v", got)
		}
		f.want("kate", http.MethodPost, "/organization-invites/accept/"+token, "", http.StatusNotFound)
		if code, body := f.do("kate", http.MethodGet, "/organization-invites/"+token, ""); code != http.StatusOK || strings.Contains(body, o) {
			t.Fatalf("get after the revoke: %d %s", code, body)
		}
		if f.role(o, "kate") != "" || f.project(p.ID).IsMember("kate") {
			t.Fatal("kate joined on a revoked invitation")
		}
		f.want("owner", http.MethodDelete, list+"/"+f.orgInvites("owner", o)["boss@example.invalid"].ID, "", http.StatusOK)
		f.want("owner", http.MethodDelete, list+"/missing", "", http.StatusNotFound)
	})
}
