//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// madeInvite is what the create and the list answer of an invitation that the tests compare.
type madeInvite struct {
	ID        string `json:"id"`
	Email     string `json:"email"`
	InviteURL string `json:"inviteUrl"`
}

// inviteTo is POST /organizations/{orgID}/member as sub: the invitation its 202 answers.
func (f *authzFixture) inviteTo(sub, orgID, email string) madeInvite {
	f.t.Helper()
	code, body := f.do(sub, http.MethodPost, "/organizations/"+orgID+"/member", `{"email":"`+email+`","role":"MEMBER"}`)
	var env struct {
		Data madeInvite `json:"data"`
	}
	if code != http.StatusAccepted || json.Unmarshal([]byte(body), &env) != nil || env.Data.InviteURL == "" {
		f.t.Fatalf("invite %s to %s as %s: %d %s", email, orgID, sub, code, body)
	}
	return env.Data
}

// pendingOrgInvites is GET /organizations/{orgID}/invites as sub, in the order answered.
func (f *authzFixture) pendingOrgInvites(sub, orgID string) []madeInvite {
	f.t.Helper()
	code, body := f.do(sub, http.MethodGet, "/organizations/"+orgID+"/invites", "")
	var env struct {
		Data []madeInvite `json:"data"`
	}
	if code != http.StatusOK || json.Unmarshal([]byte(body), &env) != nil {
		f.t.Fatalf("invites of %s as %s: %d %s", orgID, sub, code, body)
	}
	return env.Data
}

// #798: the link of a pending organization invitation was answered once, by its create.
func TestOrganizationPendingInvitationsAreListed(t *testing.T) {
	f := newAuthzFixture(t)
	o := f.org("acme", map[string]string{"owner": rbac.RoleOwner, "admin": rbac.RoleAdmin, "member": rbac.RoleMember})
	o2 := f.org("other", map[string]string{"owner2": rbac.RoleOwner})
	f.person("kate", "lee", "joan")
	kate := f.inviteTo("owner", o, "kate@example.invalid")
	list := "/organizations/" + o + "/invites"

	t.Run("an invitation made is listed with the link its create answered", func(t *testing.T) {
		got := f.pendingOrgInvites("owner", o)
		if len(got) != 1 || got[0] != kate {
			t.Fatalf("listed %+v, made %+v", got, kate)
		}
		if !strings.HasSuffix(kate.InviteURL, "/join-organization?invite-token="+f.inviteToken("kate", o)) {
			t.Fatalf("kate's link %q", kate.InviteURL)
		}
	})

	t.Run("the answer holds these eight fields and no other", func(t *testing.T) {
		_, body := f.do("admin", http.MethodGet, list, "")
		var env struct {
			Data []map[string]any `json:"data"`
		}
		if err := json.Unmarshal([]byte(body), &env); err != nil || len(env.Data) != 1 {
			t.Fatalf("list: %v %s", err, body)
		}
		inv := env.Data[0]
		for _, k := range []string{"id", "expiresAt", "inviteUrl"} { // differ per invitation
			if s, _ := inv[k].(string); s == "" {
				t.Fatalf("no %s in %s", k, body)
			}
			inv[k] = "*"
		}
		got, _ := json.Marshal(inv)
		if want := `{"email":"kate@example.invalid","expiresAt":"*","id":"*","inviteUrl":"*","invitedBy":"owner","mailConfigured":false,"projectIds":null,"role":"MEMBER"}`; string(got) != want {
			t.Fatalf("answer %s, want %s", got, want)
		}
	})

	t.Run("the answer is not stored by a cache", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, list, nil)
		req = req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{Sub: "owner"}))
		w := httptest.NewRecorder()
		f.router.ServeHTTP(w, req)
		if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("list: %d Cache-Control %q", w.Code, w.Header().Get("Cache-Control"))
		}
	})

	t.Run("two are listed oldest first", func(t *testing.T) {
		lee := f.inviteTo("admin", o, "lee@example.invalid")
		// A row that was written again is read last from the table: the order is the invitations' age.
		if _, err := f.db.C("organizationInvite").SetFields(context.Background(), pgdoc.M{"_id": kate.ID}, pgdoc.M{"role": rbac.RoleMember}, nil); err != nil {
			t.Fatal(err)
		}
		if got := f.pendingOrgInvites("owner", o); len(got) != 2 || got[0] != kate || got[1] != lee {
			t.Fatalf("listed %+v, want kate then lee", got)
		}
	})

	t.Run("one declined, accepted or past its end is not listed", func(t *testing.T) {
		f.want("lee", http.MethodPost, "/organization-invites/decline/"+f.inviteToken("lee", o), "", http.StatusAccepted)
		f.join("owner", o, "joan", `{"email":"joan@example.invalid","role":"MEMBER"}`)
		past := f.inviteTo("owner", o, "past@example.invalid")
		if _, err := f.db.C("organizationInvite").SetFields(context.Background(), pgdoc.M{"_id": past.ID},
			pgdoc.M{"expiresAt": time.Now().UTC().Add(-time.Second)}, nil); err != nil {
			t.Fatal(err)
		}
		if got := f.pendingOrgInvites("owner", o); len(got) != 1 || got[0] != kate {
			t.Fatalf("listed %+v, want kate alone", got)
		}
	})

	t.Run("a member without organization:manage_members is refused", func(t *testing.T) {
		f.want("member", http.MethodGet, list, "", http.StatusForbidden)
	})

	t.Run("a caller outside the organization gets 400", func(t *testing.T) {
		f.want("owner2", http.MethodGet, list, "", http.StatusBadRequest)
	})

	t.Run("another organization's invitations are not in the list", func(t *testing.T) {
		lee := f.inviteTo("owner2", o2, "lee@example.invalid")
		if got := f.pendingOrgInvites("owner", o); len(got) != 1 || got[0] != kate {
			t.Fatalf("acme lists %+v, want kate alone", got)
		}
		if got := f.pendingOrgInvites("owner2", o2); len(got) != 1 || got[0] != lee {
			t.Fatalf("other lists %+v, want lee alone", got)
		}
	})

	// A new invitation replaces the earlier one of that address: the earlier link finds nothing, the address stays invited.
	t.Run("inviting the same address again replaces the invitation and its link", func(t *testing.T) {
		old := f.inviteToken("kate", o)
		again := f.inviteTo("admin", o, "kate@example.invalid")
		if got := f.pendingOrgInvites("owner", o); len(got) != 1 || got[0] != again || again.InviteURL == kate.InviteURL {
			t.Fatalf("listed %+v, want the new invitation %+v alone", got, again)
		}
		f.want("kate", http.MethodPost, "/organization-invites/accept/"+old, "", http.StatusNotFound)
	})
}
