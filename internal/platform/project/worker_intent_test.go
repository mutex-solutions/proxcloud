package project

import (
	"errors"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
)

func TestWorkerIntentRequiresLifecycleCheck(t *testing.T) {
	_, _, err := (&Handler{}).RecordWorkerIntent(t.Context(), "s", "l", metal.WorkerIntentRequest{}, "op", nil)
	if !errors.Is(err, metal.ErrConflict) {
		t.Fatal(err)
	}
}

func TestWorkerIntentReceiptMustMatch(t *testing.T) {
	target := cloud.DatabaseTarget{Target: "site", Epoch: "epoch", ArgoNamespaceUID: "ns-uid"}
	cfg := kamaji.Config{Lifecycle: &target, ArgoNamespace: "argo"}
	cr := cloud.CloudResource{ID: "row", ExternalID: "c", ServiceID: "k"}
	c := metal.WorkerCandidate{Binding: metal.NetworkBinding{NetworkRequest: metal.NetworkRequest{ProjectID: "p", ServiceID: "compute", VNet: "v"}}}
	r := metal.WorkerReport{ApplicationUID: "app"}
	base := cloud.ClusterLifecycle{RowID: "row", ProjectID: "p", ServiceID: "k", ClusterID: "c", ComputeID: "compute", Target: target, ArgoNamespace: "argo", Pool: "pc-p", Bridge: "v", CreateID: "create", MarkerUID: "marker", ApplicationUID: "app", SecretUIDs: map[string]string{kamaji.CloudSecretName("c"): "cloud-uid"}}
	if !workerLifecycleMatches(&base, &cr, c, r, "pc-p", cfg) {
		t.Fatal("exact receipt refused")
	}
	if workerLifecycleMatches(nil, &cr, c, r, "pc-p", cfg) {
		t.Fatal("legacy cluster passed")
	}
	for _, edit := range []func(*cloud.ClusterLifecycle){func(a *cloud.ClusterLifecycle) { a.RowID = "replacement" }, func(a *cloud.ClusterLifecycle) { a.DeleteID = "deleting" }, func(a *cloud.ClusterLifecycle) { a.ApplicationUID = "replacement" }, func(a *cloud.ClusterLifecycle) { a.Target.Epoch = "restored" }, func(a *cloud.ClusterLifecycle) { a.SecretUIDs = nil }, func(a *cloud.ClusterLifecycle) { a.ComputeID = "other" }, func(a *cloud.ClusterLifecycle) { a.Bridge = "other" }, func(a *cloud.ClusterLifecycle) { a.MarkerUID = "" }, func(a *cloud.ClusterLifecycle) { a.ArgoNamespace = "other" }} {
		a := base
		edit(&a)
		if workerLifecycleMatches(&a, &cr, c, r, "pc-p", cfg) {
			t.Fatal("mismatched receipt passed", a)
		}
	}
}
