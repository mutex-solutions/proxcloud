//go:build integration

package project

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dbaas"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// The delete of a database whose platform does not answer is a 503, and the row stays for the next try.
func TestDatabaseDeleteWhilePlatformIsAway(t *testing.T) {
	db, _ := serverJobDB(t.Context(), t, nil)
	for coll, doc := range map[string]pgdoc.M{
		"project":         {"_id": "p1", "name": "p1", "status": StatusEnabled, "organizationId": "org1", "services": []any{pgdoc.M{"serviceId": "dbs"}}},
		"externalService": {"_id": "dbs", "type": externalservice.TypeCloud, "config": pgdoc.M{"provider": "dbaas"}},
		"cloudResource": {"_id": "row", "projectId": "p1", "serviceId": "dbs", "externalId": "pc-d-01234567",
			"type": cloud.TypeDatabaseCluster, "data": pgdoc.M{"database": pgdoc.M{"name": "orders"}}},
	} {
		if _, err := db.C(coll).InsertOne(t.Context(), doc); err != nil {
			t.Fatal(err)
		}
	}
	h := &Handler{svc: &Service{repo: NewRepo(db)}, policy: NewPolicy(nil), cloud: cloud.NewRepo(db),
		esSvc: externalservice.NewService(externalservice.NewRepo(db), nil), audit: audit.NewService(audit.NewRepo(db), nil)}
	h.dbaasFor = func(es *externalservice.ExternalService) (*dbaas.Service, error) {
		s := dbaas.NewWithAPI(awayAPI{}, dbaas.Config{}, es.ID)
		s.SetCleanupStore(h.cloud)
		return s, nil
	}
	router := chi.NewRouter()
	router.Delete("/project/{id}/cloud/{resourceId}", h.cloudDelete)
	ctx := httpx.WithRC(t.Context(), &httpx.RequestContext{Sub: "machine", ProjectToken: &httpx.ProjectToken{
		ProjectID: "p1", Level: "full", ServiceAccount: &httpx.ServiceAccount{ID: "machine", OrganizationID: "org1", Level: "full"},
	}})
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodDelete, "/project/p1/cloud/row?type=DATABASE_CLUSTER&serviceId=dbs", nil))
	wantAway(t, w)
	if row, err := h.cloud.FindByServiceIDAndExternalID(t.Context(), "dbs", "pc-d-01234567"); err != nil || row == nil {
		t.Fatalf("the row is gone: %v, %v", row, err)
	}
}
