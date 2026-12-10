//go:build integration

package integration

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
)

// join invites sub's address as inviter and has sub accept: the way into an organization.
func (f *authzFixture) join(inviter, orgID, sub, body string) {
	f.t.Helper()
	f.want(inviter, http.MethodPost, "/organizations/"+orgID+"/member", body, http.StatusAccepted)
	f.want(sub, http.MethodPost, "/organization-invites/accept/"+f.inviteToken(sub, orgID), "", http.StatusAccepted)
}

// inviteToken is the token of sub's pending invitation to orgID, as the invitee's console reads it.
func (f *authzFixture) inviteToken(sub, orgID string) string {
	f.t.Helper()
	code, body := f.do(sub, http.MethodGet, "/organization-invites/mine", "")
	var out struct {
		Data []struct {
			Token          string `json:"token"`
			OrganizationID string `json:"organizationId"`
		} `json:"data"`
	}
	if code != http.StatusOK || json.Unmarshal([]byte(body), &out) != nil {
		f.t.Fatalf("invitations of %s: %d %s", sub, code, body)
	}
	for _, inv := range out.Data {
		if inv.OrganizationID == orgID {
			return inv.Token
		}
	}
	f.t.Fatalf("%s has no invitation to %s: %s", sub, orgID, body)
	return ""
}

// #592. Adding a member by email put any verified account into the organization without its
// consent, and the answer told the caller whether an address had an account.
func TestOrganizationMembershipIsByInvitation(t *testing.T) {
	f := newAuthzFixture(t)
	o := f.org("acme", map[string]string{"owner": rbac.RoleOwner, "admin": rbac.RoleAdmin})
	f.person("known", "other")
	member := "/organizations/" + o + "/member"

	t.Run("a known and an unknown address get the same answer", func(t *testing.T) {
		shape := func(email string) (int, map[string]any) {
			code, body := f.do("owner", http.MethodPost, member, `{"email":"`+email+`","role":"MEMBER"}`)
			var out map[string]any
			if err := json.Unmarshal([]byte(body), &out); err != nil {
				t.Fatalf("%s: %d %q", email, code, body)
			}
			// What differs between two invitations whatever the address: its id, address, time and link.
			if data, ok := out["data"].(map[string]any); ok {
				for _, k := range []string{"id", "email", "expiresAt", "inviteUrl"} {
					if data[k] != nil && data[k] != "" {
						data[k] = "*"
					}
				}
			}
			return code, out
		}
		knownCode, known := shape("known@example.invalid")
		unknownCode, unknown := shape("nobody@example.invalid")
		if knownCode != http.StatusAccepted || unknownCode != knownCode {
			t.Fatalf("known %d %v, unknown %d %v", knownCode, known, unknownCode, unknown)
		}
		a, _ := json.Marshal(known)
		b, _ := json.Marshal(unknown)
		if string(a) != string(b) {
			t.Fatalf("the answers differ:\nknown   %s\nunknown %s", a, b)
		}
		if want := `{"data":{"email":"*","expiresAt":"*","id":"*","inviteUrl":"*","mailConfigured":false,"role":"MEMBER"}}`; string(a) != want {
			t.Fatalf("answer %s, want %s", a, want)
		}
	})

	t.Run("nobody is a member before accepting", func(t *testing.T) {
		if got := f.role(o, "known"); got != "" {
			t.Fatalf("invited person is already %q", got)
		}
		if code, body := f.do("known", http.MethodGet, "/organizations", ""); code != http.StatusOK || strings.Contains(body, o) {
			t.Fatalf("the organization is in the invited person's list: %d %s", code, body)
		}
	})

	t.Run("only the invited verified address accepts", func(t *testing.T) {
		token := f.inviteToken("known", o)
		f.want("other", http.MethodPost, "/organization-invites/accept/"+token, "", http.StatusForbidden) // another address, masked
		// An account that claims the address without the identity provider verifying it.
		mustInsert(t, f.db, "users", user.User{Sub: "claimer", Email: "known@example.invalid"})
		f.want("claimer", http.MethodPost, "/organization-invites/accept/"+token, "", http.StatusForbidden)
		if f.role(o, "other") != "" || f.role(o, "claimer") != "" {
			t.Fatal("someone else joined on the invitation")
		}
		f.want("known", http.MethodPost, "/organization-invites/accept/"+token, "", http.StatusAccepted)
		if got := f.role(o, "known"); got != rbac.RoleMember {
			t.Fatalf("after accepting: %q", got)
		}
		f.want("known", http.MethodPost, "/organization-invites/accept/"+token, "", http.StatusNotFound) // used up
	})

	t.Run("an address that signs up later accepts", func(t *testing.T) {
		f.person("nobody")
		f.want("nobody", http.MethodPost, "/organization-invites/decline/"+f.inviteToken("nobody", o), "", http.StatusAccepted)
		if f.role(o, "nobody") != "" {
			t.Fatal("a declined invitation made a member")
		}
		f.join("owner", o, "nobody", `{"email":"Nobody@Example.invalid ","role":"MEMBER"}`)
		if got := f.role(o, "nobody"); got != rbac.RoleMember {
			t.Fatalf("after accepting: %q", got)
		}
	})

	t.Run("an invitation does not outlive its sender's right to give the role", func(t *testing.T) {
		f.person("late")
		f.want("admin", http.MethodPost, member, `{"email":"late@example.invalid","role":"ADMIN"}`, http.StatusAccepted)
		token := f.inviteToken("late", o)
		f.want("owner", http.MethodDelete, member+"/admin", "", http.StatusOK)
		f.want("late", http.MethodPost, "/organization-invites/accept/"+token, "", http.StatusForbidden)
		if got := f.role(o, "late"); got != "" {
			t.Fatalf("joined as %q on the invitation of someone who left", got)
		}
	})
}
