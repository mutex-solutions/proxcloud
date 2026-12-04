//go:build integration

package project

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dbaas"
	"github.com/mutex-solutions/proxcloud/internal/cloud/providers"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// dbaasCreateReachedAPI fails a create at its first call to the cluster and counts it: a create the name check let
// through then shows as a wrong status, not as a panic of the unimplemented API.
type dbaasCreateReachedAPI struct {
	*readInvariantAPI
	reached int
}

func (a *dbaasCreateReachedAPI) EnsureNamespace(context.Context, string, map[string]string, map[string]string) error {
	a.reached++
	return errors.New("the create reached the cluster")
}

// A create under a name that a database of the project has, against a real PostgreSQL (the rows are what the check
// reads): 409 with the name, in another letter case and with spaces around it, before anything reaches the cluster,
// and no second row.
func TestDbaasCreateRefusesATakenName(t *testing.T) {
	ctx := context.Background()
	pgc, err := tcpostgres.Run(ctx, "postgres:17-alpine", tcpostgres.WithDatabase("d"), tcpostgres.WithUsername("u"), tcpostgres.WithPassword("p"), tcpostgres.BasicWaitStrategies())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = testcontainers.TerminateContainer(pgc) }()
	dsn, _ := pgc.ConnectionString(ctx, "sslmode=disable")
	db, err := pgdoc.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close(ctx)

	h, a, p, es, _ := readInvariantFixture(dbaas.EnginePostgreSQL, 1, false)
	h.cloud = cloud.NewRepo(db)
	fixture, err := h.dbaasFor(es)
	if err != nil {
		t.Fatal(err)
	}
	api := &dbaasCreateReachedAPI{readInvariantAPI: a}
	svc := dbaas.NewWithAPI(api, fixture.Config(), es.ID)
	h.dbaasFor = func(*externalservice.ExternalService) (*dbaas.Service, error) { return svc, nil }

	now := time.Now().UTC()
	if _, err := h.cloud.Insert(ctx, &cloud.CloudResource{ServiceID: es.ID, ProjectID: p.ID, Type: cloud.TypeDatabaseCluster, ExternalID: "pc-d-01234567",
		Data: map[string]any{"database": map[string]any{"name": "Orders DB"}}, CreatedAt: &now, UpdatedAt: &now}); err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{"orders db", "  Orders DB  ", " ORDERS DB"} {
		w := httptest.NewRecorder()
		h.dbaasCreate(w, httptest.NewRequest(http.MethodPost, "/fixture", nil), nil, p, es, providers.CreateRequest{Type: cloud.TypeDatabaseCluster, Data: map[string]any{
			"name": name, "engine": dbaas.EnginePostgreSQL, "version": "fixture", "replicas": float64(1), "cpu": float64(2), "memoryGiB": float64(4), "storageGiB": float64(20)}})
		if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "a database named "+name+" already exists in this project") {
			t.Errorf("create %q: %d %s, want 409 that names it", name, w.Code, w.Body.String())
		}
	}
	if api.reached != 0 || a.applies != 0 || a.secretWrites != 0 {
		t.Errorf("a refused create reached the cluster: %d namespace calls, %d applies, %d secret writes", api.reached, a.applies, a.secretWrites)
	}
	rows, err := h.cloud.FindByProjectAndType(ctx, p.ID, cloud.TypeDatabaseCluster)
	if err != nil || len(rows) != 1 {
		t.Fatalf("%d databases of the project (%v), want the one that was there", len(rows), err)
	}
}
