//go:build integration

package integration

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/admin"
	"github.com/mutex-solutions/proxcloud/internal/platform/adminapi"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// H2 for an organization. A project with no profile of its own pays with its organization's, so an operator who re-points
// the organization's billingProfileId at 10:20 moves it. That write went around the charge job: the profile left was never
// charged the hour in progress, and the one joined opened each item at the resource's creation and billed hours 8 and 9 again.
// Both operator surfaces write the field.
func TestOrganizationProfileChangeSettlesItsProjects(t *testing.T) {
	for _, via := range []string{"admin", "admin-api"} {
		t.Run(via, func(t *testing.T) {
			ctx := context.Background()
			f := newUnratedFixture(t, nil)
			a, b := f.profile(billing.StatusActive), f.profile(billing.StatusActive)
			id := f.project("", project.StatusEnabled, oct(10, 8, 0))
			p, err := project.NewRepo(f.db).FindByID(ctx, id)
			if err != nil || p == nil {
				t.Fatalf("project: %v %v", p, err)
			}
			f.set("organization", p.OrganizationID, pgdoc.M{"billingProfileId": a})
			// A project on its own profile stays where it is.
			own := f.project(a, project.StatusEnabled, oct(10, 8, 0))
			f.set("project", own, pgdoc.M{"organizationId": p.OrganizationID})
			f.hourly(oct(10, 9, 0), oct(10, 10, 0))
			f.wantBilled("the organization's profile, two hours of two projects", a, oct(10, 0, 0), "4")

			f.now = oct(10, 10, 20)
			if code, body := f.repointOrganization(via, p.OrganizationID, b); code != http.StatusOK {
				t.Fatalf("re-point the organization: %d %s", code, body)
			}
			f.wantBilled("the profile left, charged up to the move", a, oct(10, 0, 0), "5")
			f.wantBilled("the profile joined, at the move", b, oct(10, 0, 0), "0")

			f.hourly(oct(10, 11, 0))
			f.wantBilled("the profile joined, the hour of the move", b, oct(10, 0, 0), "0") // was 3: hours 8, 9 and 10 again
			f.wantBilled("the profile left, the hour of the move and the project on its own profile", a, oct(10, 0, 0), "6")
			f.hourly(oct(10, 12, 0))
			f.wantBilled("the profile joined, its first whole hour", b, oct(10, 0, 0), "1")
			f.wantBilled("the profile left, its own project only", a, oct(10, 0, 0), "7")
		})
	}
}

// A project arrives in the organization while its profile changes. The change waits for the arrival and settles that project
// too: left out, the profile joined billed its hours 8, 9 and 10 a second time.
func TestOrganizationProfileChangeSettlesAnArrival(t *testing.T) {
	f := newUnratedFixture(t, nil)
	a, b := f.profile(billing.StatusActive), f.profile(billing.StatusActive)
	id := f.project(a, project.StatusEnabled, oct(10, 8, 0))
	target := mustInsertID(t, f.db, "organization", pgdoc.M{"name": "target", "billingProfileId": a})
	f.hourly(oct(10, 9, 0), oct(10, 10, 0))
	f.now = oct(10, 10, 20)
	type answer struct {
		code int
		body string
	}
	done := make(chan answer, 1)
	if err := org.NewRepo(f.db).InOrganization(t.Context(), target, func(ctx context.Context) error {
		if _, err := f.db.C("project").SetByID(ctx, id, pgdoc.M{"organizationId": target, "billingProfileId": ""}, nil); err != nil {
			return err
		}
		go func() {
			code, body := f.repointOrganization("admin", target, b)
			done <- answer{code, body}
		}()
		return untilOneWaits(f.db, func() bool { return len(done) > 0 })
	}); err != nil {
		t.Fatal(err)
	}
	if got := <-done; got.code != http.StatusOK {
		t.Fatalf("re-point the organization: %d %s", got.code, got.body)
	}
	f.hourly(oct(10, 11, 0))
	f.wantBilled("the profile left, up to the hour of the move", a, oct(10, 0, 0), "3")
	f.wantBilled("the profile joined, nothing of it", b, oct(10, 0, 0), "0")
}

// Two operators re-point one organization: A to B at 10:20, and to C at 12:10. The second call starts while the first is at
// work and the organization still reads A. It must settle B, which paid for the hours 11 and 12, and not A again.
func TestTwoOrganizationProfileChangesSettleInTurn(t *testing.T) {
	f := newUnratedFixture(t, nil)
	a, b, c := f.profile(billing.StatusActive), f.profile(billing.StatusActive), f.profile(billing.StatusActive)
	id := f.project("", project.StatusEnabled, oct(10, 8, 0))
	p, err := project.NewRepo(f.db).FindByID(t.Context(), id)
	if err != nil || p == nil {
		t.Fatalf("project: %v %v", p, err)
	}
	f.set("organization", p.OrganizationID, pgdoc.M{"billingProfileId": a})
	f.hourly(oct(10, 9, 0), oct(10, 10, 0))
	f.now = oct(10, 10, 20)
	type answer struct {
		code int
		body string
	}
	done := make(chan answer, 1)
	if err := f.driver.MoveOrganization(t.Context(), p.OrganizationID, func(ctx context.Context) error {
		if _, err := f.db.C("organization").SetByID(ctx, p.OrganizationID, pgdoc.M{"billingProfileId": b}, nil); err != nil {
			return err
		}
		f.now = oct(10, 12, 10) // this move has its time already
		go func() {
			code, body := f.repointOrganization("admin", p.OrganizationID, c)
			done <- answer{code, body}
		}()
		return untilOneWaits(f.db, func() bool { return len(done) > 0 })
	}); err != nil {
		t.Fatal(err)
	}
	if got := <-done; got.code != http.StatusOK {
		t.Fatalf("the second change: %d %s", got.code, got.body)
	}
	f.wantBilled("A, up to the hour of the first change", a, oct(10, 0, 0), "3")
	f.wantBilled("B, up to the hour of the second change", b, oct(10, 0, 0), "2")
	f.wantBilled("C, at the change", c, oct(10, 0, 0), "0")
	f.hourly(oct(10, 14, 0))
	f.wantBilled("C, its first whole hour", c, oct(10, 0, 0), "1")
}

// A rename reads the organization on A and waits while another operator moves it to B. It must not put A back: that was a
// second payer change that nobody settled, and A paid for the hours of B.
func TestRenameDoesNotUndoAPayerChange(t *testing.T) {
	for _, via := range []string{"admin", "admin-api", "client"} {
		t.Run(via, func(t *testing.T) {
			f := newUnratedFixture(t, nil)
			a, b := f.profile(billing.StatusActive), f.profile(billing.StatusActive)
			id := f.project("", project.StatusEnabled, oct(10, 8, 0))
			p, err := project.NewRepo(f.db).FindByID(t.Context(), id)
			if err != nil || p == nil {
				t.Fatalf("project: %v %v", p, err)
			}
			f.set("organization", p.OrganizationID, pgdoc.M{"billingProfileId": a})
			mustInsert(t, f.db, "organization_members", pgdoc.M{"organizationId": p.OrganizationID, "sub": "owner", "roles": []string{"OWNER"}})
			f.hourly(oct(10, 9, 0), oct(10, 10, 0))
			f.now = oct(10, 10, 20)
			rename := func() error {
				if via == "client" {
					_, err := org.NewService(org.NewRepo(f.db), billing.NewRepo(f.db), nil).UpdateOrganization(context.Background(), p.OrganizationID, "owner", "renamed", "")
					return err
				}
				if code, body := f.putOrganization(via, p.OrganizationID, `{"name":"renamed"}`); code != http.StatusOK {
					return fmt.Errorf("%d %s", code, body)
				}
				return nil
			}
			done := make(chan error, 1)
			if err := f.driver.MoveOrganization(t.Context(), p.OrganizationID, func(ctx context.Context) error {
				if _, err := f.db.C("organization").SetByID(ctx, p.OrganizationID, pgdoc.M{"billingProfileId": b}, nil); err != nil {
					return err
				}
				go func() { done <- rename() }()
				return untilOneWaits(f.db, func() bool { return len(done) > 0 })
			}); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatalf("rename: %v", err)
			}
			o, err := org.NewRepo(f.db).FindByID(t.Context(), p.OrganizationID)
			if err != nil || o == nil || o.Name != "renamed" || o.BillingProfileID != b {
				t.Fatalf("after the rename: %+v %v, want the payer %s", o, err, b)
			}
			f.hourly(oct(10, 11, 0), oct(10, 12, 0))
			f.wantBilled("the profile left, up to the hour of the move", a, oct(10, 0, 0), "3")
			f.wantBilled("the profile joined, its first whole hour", b, oct(10, 0, 0), "1")
		})
	}
}

// repointOrganization sets the organization's billingProfileId through one operator surface, as the API wires it.
func (f *unratedFixture) repointOrganization(via, orgID, profileID string) (int, string) {
	f.t.Helper()
	switch via {
	case "admin":
		return f.putOrganization(via, orgID, `{"billingProfileId":"`+profileID+`"}`)
	case "admin-api create":
		// A new profile for an organization that exists: profileID is the member's sub, the profile is made by the call.
		return f.organizationCall(via, http.MethodPost, "/billing_profiles",
			`{"organization_id":"`+orgID+`","members":[{"sub":"`+profileID+`"}],"first_name":"a","last_name":"b","email":"a@b"}`)
	}
	return f.putOrganization(via, orgID, `{"billing_profile_id":"`+profileID+`"}`)
}

func (f *unratedFixture) putOrganization(via, orgID, body string) (int, string) {
	return f.organizationCall(via, http.MethodPut, "/organizations/"+orgID, body)
}

func (f *unratedFixture) organizationCall(via, method, path, body string) (int, string) {
	r := chi.NewRouter()
	rc := &httpx.RequestContext{SigV4KeyID: "pk-test"}
	if via == "admin" {
		h := admin.NewHandler(admin.NewRepo(f.db), nil, nil, nil, nil, billing.NewRepo(f.db), nil, nil, nil, nil, "", "test-iss", "test-cid")
		h.SetProjectCloudOps(&admin.ProjectCloudOps{MoveOrganization: f.organizationMove()})
		h.Routes(r)
		path = "/admin" + path
		rc = &httpx.RequestContext{Sub: "admin-sub", Issuer: "test-iss", Azp: "test-cid"}
	} else {
		f.adminAPI().Routes(r)
	}
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req = req.WithContext(httpx.WithRC(req.Context(), rc))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w.Code, w.Body.String()
}

// organizationMove is the hold and the settlement of an organization's profile change, as the API wires them.
func (f *unratedFixture) organizationMove() func(ctx context.Context, orgID, profileID string, write func(ctx context.Context) error) error {
	orgRepo, billingRepo, users := org.NewRepo(f.db), billing.NewRepo(f.db), user.NewRepo(f.db)
	ph := project.NewHandler(project.NewService(project.NewRepo(f.db), orgRepo, billingRepo, users, nil), project.NewPolicy(org.NewPolicy(orgRepo)),
		org.NewService(orgRepo, billingRepo, nil), users, audit.NewService(audit.NewRepo(f.db), slog.Default()), billingRepo, f.cloud,
		externalservice.NewService(externalservice.NewRepo(f.db), textcrypt.New("dev-key")), nil, nil, "r1")
	ph.SetOrganizationMover(f.driver.MoveOrganization)
	return ph.MoveOrganizationBilling
}

func (f *unratedFixture) adminAPI() *adminapi.Handler {
	h := adminapi.NewHandler(f.db, org.NewRepo(f.db), user.NewRepo(f.db), nil, audit.NewService(audit.NewRepo(f.db), slog.Default()), "", "")
	h.SetOrganizationMove(f.organizationMove())
	return h
}

// The Admin API's POST /billing_profiles with an organization_id re-points that organization at the profile it makes, a NEW
// one. Its projects move with it as on an update: held, charged on the profile left up to the move, or the call refused
// and the new profile taken back out.
func TestNewProfileForAnOrganizationMovesItsProjects(t *testing.T) {
	ctx := context.Background()
	f := newUnratedFixture(t, nil)
	mustInsert(t, f.db, "users", user.User{Sub: "member-sub"})
	a := f.profile(billing.StatusActive)
	id := f.project("", project.StatusEnabled, oct(10, 8, 0))
	p, err := project.NewRepo(f.db).FindByID(ctx, id)
	if err != nil || p == nil {
		t.Fatalf("project: %v %v", p, err)
	}
	f.set("organization", p.OrganizationID, pgdoc.M{"billingProfileId": a})
	f.hourly(oct(10, 9, 0), oct(10, 10, 0))
	orgProfile := func() string {
		o, err := org.NewRepo(f.db).FindByID(ctx, p.OrganizationID)
		if err != nil || o == nil {
			t.Fatalf("organization: %v %v", o, err)
		}
		return o.BillingProfileID
	}
	profiles := func() int64 {
		n, err := f.db.C("billingProfile").Count(ctx, pgdoc.M{})
		if err != nil {
			t.Fatal(err)
		}
		return n
	}

	f.now = oct(10, 10, 20)
	mustInsert(t, f.db, "cloudResource", pgdoc.M{"_id": "bucket-1", "projectId": id, "serviceId": "svc-x", "externalId": "b1", "type": cloud.TypeBucket})
	if code, body := f.repointOrganization("admin-api create", p.OrganizationID, "member-sub"); code != http.StatusConflict || !strings.Contains(body, "Project p:") {
		t.Fatalf("a project holding a bucket: %d %s", code, body)
	}
	if orgProfile() != a || profiles() != 1 {
		t.Fatalf("refused, yet the organization is on %s with %d profiles", orgProfile(), profiles())
	}

	if _, err := f.db.C("cloudResource").DeleteByID(ctx, "bucket-1"); err != nil {
		t.Fatal(err)
	}
	if code, body := f.repointOrganization("admin-api create", p.OrganizationID, "member-sub"); code != http.StatusOK {
		t.Fatalf("create: %d %s", code, body)
	}
	if orgProfile() == a {
		t.Fatal("the organization stayed on the profile it had")
	}
	if p, _ := project.NewRepo(f.db).FindByID(ctx, id); p == nil || p.Status != project.StatusDisabled {
		t.Fatalf("held: %+v", p)
	}
	f.wantBilled("the profile left, charged up to the move", a, oct(10, 0, 0), "3")
}

// The hold disables a project that holds nothing billable when its organization moves onto a profile that cannot pay. It
// ran on the profile left until the move, so that profile is charged up to it, as for a project moved on its own: the
// project was ENABLED before the write. What it ran in the hour (a row deleted at 10:10) is billed once, by the profile left.
func TestOrganizationMoveOntoANewProfileChargesTheHeldProject(t *testing.T) {
	for _, via := range []string{"admin", "admin-api"} {
		t.Run(via, func(t *testing.T) {
			ctx := context.Background()
			f := newUnratedFixture(t, nil)
			a, b := f.profile(billing.StatusActive), f.profile(billing.StatusNew)
			id := f.project("", project.StatusEnabled, oct(10, 8, 0))
			p, err := project.NewRepo(f.db).FindByID(ctx, id)
			if err != nil || p == nil {
				t.Fatalf("project: %v %v", p, err)
			}
			f.set("organization", p.OrganizationID, pgdoc.M{"billingProfileId": a})
			f.hourly(oct(10, 9, 0), oct(10, 10, 0))
			f.wantBilled("the organization's profile, two hours", a, oct(10, 0, 0), "2")

			rows, err := f.cloud.FindByProjectAndType(ctx, id, "FLAT_TEST")
			if err != nil || len(rows) != 1 {
				t.Fatalf("rows: %v %v", rows, err)
			}
			if err := f.cloud.DeleteAndArchive(ctx, &rows[0], oct(10, 10, 10)); err != nil {
				t.Fatal(err)
			}
			f.now = oct(10, 10, 20)
			if code, body := f.repointOrganization(via, p.OrganizationID, b); code != http.StatusOK {
				t.Fatalf("re-point the organization: %d %s", code, body)
			}
			if p, _ := project.NewRepo(f.db).FindByID(ctx, id); p == nil || p.Status != project.StatusDisabled {
				t.Fatalf("held: %+v", p)
			}
			f.wantBilled("the profile left, charged up to the move", a, oct(10, 0, 0), "3")
			f.hourly(oct(10, 11, 0))
			f.wantBilled("the profile left, nothing more", a, oct(10, 0, 0), "3")
		})
	}
}
