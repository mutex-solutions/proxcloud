package project

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/powerdns"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

func TestZoneActionRefusesTooManyRecordValues(t *testing.T) {
	db, ctx := kamajiGroupsLeaseDB(t), t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	proj := &Project{ID: "p", Status: StatusEnabled, Services: []any{pgdoc.M{"serviceId": "dns"}}}
	const zone = "example.org."
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/zones/"+zone) {
			t.Error("unexpected DNS request", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(powerdns.Zone{Name: zone, Account: "proxcloud:p"})
	}))
	defer up.Close()
	es := externalservice.NewService(externalservice.NewRepo(db), textcrypt.New(""))
	resources := cloud.NewRepo(db)
	a := audit.NewService(audit.NewRepo(db), nil)
	h := NewHandler(NewService(NewRepo(db), nil, nil, nil, nil), nil, nil, nil, a, nil, resources, es, nil, nil, "")
	must(db.C("project").Upsert(ctx, proj.ID, proj))
	must(db.C("auditEvent").Ensure(ctx))
	must(db.C("externalService").Upsert(ctx, "dns", &externalservice.ExternalService{
		ID: "dns", Type: externalservice.TypeCloud, Status: externalservice.StatusPublic,
		Config: pgdoc.M{"provider": "powerdns", "apiUrl": up.URL, "nameservers": []string{"ns.example.net"}},
		Secret: es.EncryptSecret(map[string]any{"apiKey": "test"}),
	}))
	row, err := resources.Insert(ctx, &cloud.CloudResource{ProjectID: proj.ID, ServiceID: "dns", ExternalID: zone, Type: cloud.TypeDNSZone})
	must(err)
	records := make([]any, 101)
	for i := range records {
		records[i] = fmt.Sprintf("value-%d", i)
	}
	w := httptest.NewRecorder()
	h.zoneAction(w, httptest.NewRequestWithContext(ctx, http.MethodPost, "/", nil), &user.User{Sub: "customer"}, proj, row,
		"SET_RECORD", map[string]any{"name": "txt", "type": "TXT", "records": records})
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "100 values") {
		t.Fatalf("SET_RECORD: %d, %s", w.Code, w.Body)
	}
	if n, err := db.C("auditEvent").Count(ctx, pgdoc.M{}); n != 0 || err != nil {
		t.Fatalf("refused write emitted an audit event: count=%d, err=%v", n, err)
	}
}
