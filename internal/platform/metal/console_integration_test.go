package metal_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/mutex-solutions/proxcloud/internal/config"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/admin"
	"github.com/mutex-solutions/proxcloud/internal/platform/adminapi"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// Only prepare and release should start a job in this test.
type consoleMaintenance func(context.Context, string, string, string) (metal.Maintenance, bool, error)

func (m consoleMaintenance) Begin(ctx context.Context, id, evidence, actor string) (metal.Maintenance, bool, error) {
	return m(ctx, id, evidence, actor)
}

func (consoleMaintenance) Adopt(context.Context, string, string, string) (metal.Maintenance, bool, error) {
	panic("unexpected adoption")
}

func (consoleMaintenance) Return(context.Context, string, string, string, string) (metal.Receipt, bool, error) {
	panic("unexpected return")
}

func (consoleMaintenance) Restore(context.Context, string, string, string, string) (metal.Receipt, bool, error) {
	panic("unexpected restore")
}

func (consoleMaintenance) Disagreements() []string { return nil }

func (m consoleMaintenance) SendLogin(ctx context.Context, id string) error {
	_, _, err := m(ctx, id, "login", "manager")
	return err
}

// A signed-in operator works with the Metal routes under /admin/metal: the role decides, no answer carries a login, and
// each change is one audit event of that operator.
func TestMetalConsoleRoutes(t *testing.T) {
	ctx, db, s, _, _ := metalFixture(t)
	metalProject(t, ctx, db, "p1")
	for sub, role := range map[string]string{"manager": "ADMIN", "reader": "SUPPORT"} {
		if _, err := db.C("adminPermission").InsertOne(ctx, pgdoc.M{"_id": sub, "role": role}); err != nil {
			t.Fatal(err)
		}
	}
	const password, login = "fixture-write-only", "engine-login"
	if err := user.NewRepo(db).EnsureIndexes(ctx); err != nil { // as the API does at its start
		t.Fatal(err)
	}
	es := externalservice.NewService(externalservice.NewRepo(db), textcrypt.New("test-key"))
	events := audit.NewService(audit.NewRepo(db), slog.New(slog.DiscardHandler))
	api := adminapi.NewHandler(db, nil, nil, es, events, "machine-realm", "machine-client")
	api.SetMetal(s)
	api.SetMetalStock(&config.MetalSite{
		Site: "site", ServiceID: "pve", Wire: config.MetalWire{Bridge: "vmbr9", MTU: 1450},
		Engine: &config.MetalEngine{URL: "https://engine.example", CAFile: "/etc/" + login, Username: login, PasswordFile: "/etc/" + login},
		Rental: &config.MetalRental{Classes: []config.MetalClass{{Slug: "standard", Name: "Standard"}}},
	})
	logins := 0
	api.SetMetalMaintenance(consoleMaintenance(func(_ context.Context, id, evidence, actor string) (metal.Maintenance, bool, error) {
		if evidence == "login" {
			logins++
		}
		if actor != "manager" {
			t.Fatalf("maintenance requested by %q", actor)
		}
		return metal.Maintenance{MachineID: id, EvidenceRef: evidence, StartedBy: actor}, true, nil
	}))
	console := admin.NewHandler(admin.NewRepo(db), nil, nil, nil, nil, nil, nil, nil, events, es, "", "", "")
	console.SetMetalRoutes(api.MetalRoutes)
	router := chi.NewRouter()
	console.Routes(router)

	do := func(sub, method, path string, body any, want int) string {
		t.Helper()
		b, _ := json.Marshal(body)
		r := httptest.NewRequest(method, "/admin/metal"+path, strings.NewReader(string(b)))
		if body == nil {
			r.Body = io.NopCloser(strings.NewReader(""))
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r.WithContext(httpx.WithRC(ctx, &httpx.RequestContext{Sub: sub, Azp: "console"})))
		answer := w.Body.String()
		if w.Code != want {
			t.Fatalf("%s %s by %s: %d %s, want %d", method, path, sub, w.Code, answer, want)
		}
		if strings.Contains(answer, password) || strings.Contains(answer, login) || strings.Contains(answer, "bmc") {
			t.Fatalf("%s %s answered a login: %s", method, path, answer)
		}
		return answer
	}
	var enrolled struct{ Data metal.Machine }
	if err := json.Unmarshal([]byte(do("manager", http.MethodPost, "/machines", metalEnrollment(1), 201)), &enrolled); err != nil {
		t.Fatal(err)
	}
	m := enrolled.Data
	engine := metal.EngineSettings{Class: "standard", BMCAddress: "https://192.0.2.7", BMCUsername: login, BMCPassword: password, RootDisk: m.Identity.DiskSerials[0]}
	corrected := metal.Correction{Enrollment: metalEnrollment(1)}
	corrected.Identity.Serial, corrected.QualificationRef = "chassis-new", "OPS-2"
	for _, tc := range []struct {
		method, path string
		body         any
		want         int
	}{
		{"PUT", "/machines/" + m.ID + "/engine", engine, 200},
		{"PUT", "/machines/unknown/engine", engine, 404},
		{"POST", "/machines/" + m.ID + "/prepare", nil, 202},
		{"POST", "/machines/" + m.ID + "/release-quarantine", map[string]string{"evidence_ref": "OPS-1"}, 202},
		{"PUT", "/machines/" + m.ID + "/identity", corrected, 200},
		{"PUT", "/machines/unknown/identity", corrected, 404},
		{"PUT", "/machines/" + m.ID + "/identity", map[string]any{"identity": corrected.Identity}, 400},
		{"POST", "/machines/" + m.ID + "/retire", map[string]string{}, 400},
		{"POST", "/machines/" + m.ID + "/retire", map[string]string{"evidence_ref": "OPS-3"}, 200},
		{"POST", "/machines/" + m.ID + "/retire", map[string]string{"evidence_ref": "OPS-3"}, 200},
		{"PUT", "/projects/p1/limit", map[string]int{"max_machines": 2}, 200},
		{"GET", "/projects", nil, 200}, {"GET", "/site", nil, 200}, {"GET", "/stock", nil, 200}, {"GET", "/machines", nil, 200}, {"GET", "/leases", nil, 200},
	} {
		for _, sub := range []string{"reader", "stranger"} {
			do(sub, tc.method, tc.path, tc.body, 403)
		}
		answer := do("manager", tc.method, tc.path, tc.body, tc.want)
		if want := map[string]string{
			"/projects": `{"data":[{"project_id":"p1","max_machines":2,"rentals":0,"iso":false}]}`,
			"/site":     `"engine":{"url":"https://engine.example"}`,
		}[tc.path]; !strings.Contains(answer, want) {
			t.Errorf("%s: %s, want %s", tc.path, answer, want)
		}
	}

	if logins != 1 {
		t.Fatalf("the engine got the saved login %d times", logins)
	}

	// The events are written in the background.
	want := map[string]int{"CREATE METAL_MACHINE": 1, "UPDATE METAL_MACHINE": 5, "UPDATE METAL_PROJECT_LIMIT": 1}
	var got map[string]int
	for range 50 {
		rows, err := events.QueryAll(ctx, audit.Filter{}, 100)
		if err != nil {
			t.Fatal(err)
		}
		got = map[string]int{}
		for _, e := range rows {
			got[e.Action+" "+e.ResourceType]++
			if e.Actor.ID != "manager" || e.Actor.DisplayName != "manager" || e.ResourceID == "" {
				t.Fatalf("event %+v by %+v", e, e.Actor)
			}
		}
		if len(rows) >= 7 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	for k, n := range want {
		if got[k] != n || len(got) != len(want) {
			t.Fatalf("audit events %v, want %v", got, want)
		}
	}
}
