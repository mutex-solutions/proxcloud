//go:build integration

package project

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func TestCloudGetLifecycleReadsRetainedArchiveOnlyWithExactScope(t *testing.T) {
	ctx := context.Background()
	db, _ := serverJobDB(ctx, t, map[string]int{"p1": 5})
	h := &Handler{cloud: cloud.NewRepo(db)}
	powerReadHandler(t, ctx, db, h)
	at := time.Now().UTC()
	cluster := cloud.ClusterLifecycle{ProjectID: "p1", RowID: "row", ServiceID: "retired", ClusterID: "cluster",
		ComputeID: "workers", Target: cloud.DatabaseTarget{Target: "management", Epoch: "epoch", ArgoNamespaceUID: "ns-uid"},
		ArgoNamespace: "argo", Pool: "pool", Bridge: "bridge", CreateID: "creation", DeleteID: "delete",
		MarkerUID: "marker", ApplicationUID: "app", SecretUIDs: map[string]string{"cluster": "uid"},
		AcceptedAt: &at, ReleasedAt: &at, MarkerRevision: "1", MarkerGoneAt: &at}
	_, err := db.C("cloudResourceHistory").InsertOne(ctx, pgdoc.M{"cloudResourceId": cluster.RowID, "projectId": cluster.ProjectID,
		"serviceId": cluster.ServiceID, "type": cloud.TypeKubernetesCluster, "externalId": cluster.ClusterID,
		"deletedAt": at, "clusterLifecycle": cluster})
	if err != nil {
		t.Fatal(err)
	}
	router := chi.NewRouter()
	router.Get("/project/{id}/cloud/{resourceId}", h.cloudGet)
	scope := "?lifecycle=true&type=KUBERNETES_CLUSTER&serviceId=retired"
	for _, tc := range []struct {
		path string
		code int
	}{
		{"/project/p1/cloud/row" + scope, http.StatusOK},
		{"/project/p1/cloud/row", http.StatusNotFound},
		{"/project/p1/cloud/other" + scope, http.StatusNotFound},
		{"/project/p1/cloud/row?lifecycle=true&type=KUBERNETES_CLUSTER&serviceId=other", http.StatusNotFound},
		{"/project/p1/cloud/row?lifecycle=true&type=DATABASE_CLUSTER&serviceId=retired", http.StatusNotFound},
		{"/project/p1/cloud/row?lifecycle=true&type=KUBERNETES_CLUSTER", http.StatusBadRequest},
		{"/project/p1/cloud/row" + scope + "&serviceId=other", http.StatusBadRequest},
	} {
		r := httptest.NewRequest(http.MethodGet, tc.path, nil)
		r = r.WithContext(httpx.WithRC(r.Context(), &httpx.RequestContext{Sub: "alice"}))
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		if w.Code != tc.code {
			t.Fatalf("%s: got %d, want %d: %s", tc.path, w.Code, tc.code, w.Body)
		}
		if tc.code == http.StatusOK {
			var envelope struct{ Data map[string]string }
			if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil || len(envelope.Data) != 5 || envelope.Data["state"] != "RELEASED" || envelope.Data["id"] != "row" || envelope.Data["serviceId"] != "retired" || envelope.Data["projectId"] != "p1" || envelope.Data["type"] != cloud.TypeKubernetesCluster {
				t.Fatalf("unexpected archive projection: %s", w.Body)
			}
		}
	}
}
