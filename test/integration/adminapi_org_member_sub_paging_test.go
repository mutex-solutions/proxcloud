//go:build integration

package integration

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/adminapi"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

type orgListPage struct {
	Data       []struct{ ID string } `json:"data"`
	NextMarker *string               `json:"next_marker"`
}

// orgListPages follows next_marker from marker on and returns each page's ids joined by ",", pages joined by "|".
func orgListPages(t *testing.T, r http.Handler, query, marker string, limit int) string {
	t.Helper()
	q, err := url.ParseQuery(query)
	if err != nil {
		t.Fatal(err)
	}
	q.Set("limit", strconv.Itoa(limit))
	var pages []string
	for i := 0; i < 10; i++ {
		if marker != "" {
			q.Set("marker", marker)
		}
		req := httptest.NewRequest(http.MethodGet, "/organizations?"+q.Encode(), nil)
		req = req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{SigV4KeyID: "pk-test"}))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		var p orgListPage
		if err := json.Unmarshal(w.Body.Bytes(), &p); err != nil || w.Code != http.StatusOK {
			t.Fatalf("%s marker=%q: %d %s", query, marker, w.Code, w.Body.String())
		}
		ids := make([]string, 0, len(p.Data))
		for _, o := range p.Data {
			ids = append(ids, o.ID)
		}
		pages = append(pages, strings.Join(ids, ","))
		if p.NextMarker == nil {
			return strings.Join(pages, "|")
		}
		marker = *p.NextMarker
	}
	t.Fatalf("%s: next_marker never ends", query)
	return ""
}

// GET /organizations with member_sub and marker lists only the member's organizations, each once, and the last page
// carries no next_marker.
func TestOrgListMemberSubWithMarkerListsOnlyTheMembersOrgs(t *testing.T) {
	db := freshPG(t)
	for _, id := range []string{"o1", "o2", "o3", "o4"} {
		mustInsert(t, db, "organization", pgdoc.M{"_id": id, "name": id, "billingProfileId": "bp1"})
	}
	for _, id := range []string{"o1", "o3"} {
		mustInsert(t, db, "organization_members", pgdoc.M{"organizationId": id, "sub": "alice", "roles": []string{"OWNER"}})
	}
	// carol is in p1, p3, p4 and p5, whose names and billing profiles differ.
	for _, d := range []pgdoc.M{
		{"_id": "p1", "name": "a", "billingProfileId": "bp1"},
		{"_id": "p2", "name": "a", "billingProfileId": "bp1"},
		{"_id": "p3", "name": "b", "billingProfileId": "bp2"},
		{"_id": "p4", "name": "a", "billingProfileId": "bp2"},
		{"_id": "p5", "name": "a", "billingProfileId": "bp1"},
		{"_id": "p6", "name": "a", "billingProfileId": "bp1"},
	} {
		mustInsert(t, db, "organization", d)
	}
	for _, id := range []string{"p1", "p3", "p4", "p5"} {
		mustInsert(t, db, "organization_members", pgdoc.M{"organizationId": id, "sub": "carol", "roles": []string{"OWNER"}})
	}
	mustInsert(t, db, "users", pgdoc.M{"_id": "user-bob", "sub": "bob", "email": "bob@example.com"})
	h := adminapi.NewHandler(db, org.NewRepo(db), user.NewRepo(db), externalservice.NewService(externalservice.NewRepo(db), textcrypt.New("dev-key")),
		audit.NewService(audit.NewRepo(db), slog.Default()), "", "")
	r := chi.NewRouter()
	h.Routes(r)

	for _, c := range []struct {
		name, query, marker string
		limit               int
		want                string
	}{
		{"member, limit 1", "member_sub=alice", "", 1, "o1|o3"},
		{"member, limit 2", "member_sub=alice", "", 2, "o1,o3"},
		{"member, marker between", "member_sub=alice", "o2", 1, "o3"},
		{"member, marker past the last", "member_sub=alice", "o4", 1, ""},
		{"user in no organization, marker", "member_sub=bob", "o2", 1, ""},
		{"unknown sub, marker", "member_sub=nobody", "o2", 1, ""},
		{"member and name, marker", "member_sub=carol&name=a", "p2", 1, "p4|p5"},
		{"member and billing profile, marker", "member_sub=carol&billing_profile_id=bp1", "p2", 1, "p5"},
		{"member, name and billing profile, marker", "member_sub=carol&name=a&billing_profile_id=bp2", "p1", 1, "p4"},
		{"member and name, marker, exactly limit left", "member_sub=carol&name=a", "p2", 2, "p4,p5"},
		{"no member_sub, limit 4", "", "", 4, "o1,o2,o3,o4|p1,p2,p3,p4|p5,p6"},
		{"no member_sub, marker", "", "o2", 3, "o2,o3,o4|p1,p2,p3|p4,p5,p6"},
	} {
		if got := orgListPages(t, r, c.query, c.marker, c.limit); got != c.want {
			t.Errorf("%s: pages %q, want %q", c.name, got, c.want)
		}
	}
}

// The Admin API's member events say who the member is, not only in which organization.
func TestAdminAPIMemberEventsNameTheMember(t *testing.T) {
	db := freshPG(t)
	mustInsert(t, db, "organization", pgdoc.M{"_id": "o1", "name": "acme"})
	mustInsert(t, db, "users", pgdoc.M{"_id": "user-bob", "sub": "bob", "email": "bob@example.com"})
	h := adminapi.NewHandler(db, org.NewRepo(db), user.NewRepo(db), nil, audit.NewService(audit.NewRepo(db), slog.Default()), "", "")
	r := chi.NewRouter()
	h.Routes(r)
	for _, c := range []struct{ method, path, body, action, want string }{
		{"POST", "", `{"sub":"bob","role":"MEMBER"}`, audit.ActionAddMember, "[{member.bob <nil> MEMBER}]"},
		{"PUT", "/bob/role", `{"role":"ADMIN"}`, audit.ActionChangeRole, "[{member.bob MEMBER ADMIN}]"},
		{"DELETE", "/bob", "", audit.ActionRemoveMember, "[{member.bob ADMIN <nil>}]"},
	} {
		if w := doAdmin(r, &httpx.RequestContext{SigV4KeyID: "pk1"}, c.method, "/organizations/o1/members"+c.path, c.body); w.Code >= 300 {
			t.Fatalf("%s: %d %s", c.action, w.Code, w.Body)
		}
		if got := fmt.Sprint(auditEvents(t, db, pgdoc.M{"action": c.action})[0].Changes); got != c.want {
			t.Errorf("%s: %s, want %s", c.action, got, c.want)
		}
	}
}
