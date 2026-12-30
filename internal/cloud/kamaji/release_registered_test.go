package kamaji

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

type releaseFake struct {
	*lifecycleFake
	mode              string
	deletes, releases int
	archived          bool
}

func (f *releaseFake) ListSecretsAllNamespaces(ctx context.Context, sel string) ([]map[string]any, error) {
	if f.mode == "list failed" {
		return nil, errors.New("legacy list failed")
	}
	return f.fakeAPI.ListSecretsAllNamespaces(ctx, sel)
}

func (f *releaseFake) PendingClusterDeletes(context.Context, string, string) ([]cloud.ClusterLifecycle, error) {
	if f.archived || f.registration.DeleteID == "" {
		return nil, nil
	}
	return []cloud.ClusterLifecycle{*f.registration}, nil
}
func (f *releaseFake) BeginClusterDelete(_ context.Context, a cloud.ClusterLifecycle, op string) error {
	if !reflect.DeepEqual(*f.registration, a) || f.mode == "intent" {
		return cloud.ErrClusterLifecycle
	}
	a.DeleteID = op
	f.registration = &a
	return nil
}
func (f *releaseFake) AcceptClusterDelete(_ context.Context, a cloud.ClusterLifecycle, at time.Time) error {
	if !reflect.DeepEqual(*f.registration, a) || f.mode == "accept" {
		return cloud.ErrClusterLifecycle
	}
	a.AcceptedAt = &at
	f.registration = &a
	return nil
}
func (f *releaseFake) RecordClusterRelease(_ context.Context, a cloud.ClusterLifecycle, rev string, at time.Time) error {
	if !reflect.DeepEqual(*f.registration, a) || f.mode == "receipt" || f.releases == 0 || a.AcceptedAt == nil || rev == "" {
		return cloud.ErrClusterLifecycle
	}
	a.ReleasedAt, a.MarkerRevision = &at, rev
	f.registration = &a
	return nil
}
func (f *releaseFake) ArchiveClusterRelease(_ context.Context, a cloud.ClusterLifecycle, at time.Time) error {
	if !reflect.DeepEqual(*f.registration, a) || f.mode == "archive" || a.ReleasedAt == nil || at.Before(*a.ReleasedAt) || len(f.secretObjs) != 0 {
		return cloud.ErrClusterLifecycle
	}
	f.archived = true
	return nil
}
func (f *releaseFake) GetCore(_ context.Context, _, ns, name string) (map[string]any, error) {
	if f.mode == "marker unreadable" {
		return nil, cloud.ErrClusterLifecycle
	}
	return f.secretObjs[ns+"/"+name], nil
}
func (f *releaseFake) DeleteClusterSecret(ctx context.Context, ns, name, uid, revision string) error {
	marker := f.registration != nil && name == MarkerSecretName(f.registration.ClusterID)
	if marker && f.registration.ReleasedAt == nil || digStr(f.secretObjs[ns+"/"+name], "metadata", "resourceVersion") != revision || uid == "" || digStr(f.secretObjs[ns+"/"+name], "metadata", "uid") != uid {
		return cloud.ErrClusterLifecycle
	}
	if marker && f.mode == "marker finalizer" {
		return nil
	}
	return f.DeleteSecret(ctx, ns, name)
}
func (f *releaseFake) DeleteHeldApplication(_ context.Context, ns, id, uid, revision string) error {
	app := f.apps[ns+"/"+id]
	meta := app["metadata"].(map[string]any)
	if f.registration.DeleteID == "" || meta["uid"] != uid || meta["resourceVersion"] != revision || !slices.Contains(meta["finalizers"].([]any), any(clusterDeleteFinalizer)) {
		return cloud.ErrClusterLifecycle
	}
	f.deletes++
	meta["deletionTimestamp"] = "2026-12-30T12:01:02Z"
	if f.mode == "lost delete" {
		return errors.New("response lost")
	}
	return nil
}
func (f *releaseFake) MergePatchCR(_ context.Context, _, _, _, ns, id string, patch map[string]any) (map[string]any, error) {
	app := f.apps[ns+"/"+id]
	meta := app["metadata"].(map[string]any)
	if meta["uid"] != dig(patch, "metadata", "uid") || meta["resourceVersion"] != dig(patch, "metadata", "resourceVersion") {
		return nil, cloud.ErrClusterLifecycle
	}
	meta["finalizers"] = dig(patch, "metadata", "finalizers")
	meta["annotations"].(map[string]any)[clusterDeleteAnnotation] = digStr(patch, "metadata", "annotations", clusterDeleteAnnotation)
	meta["resourceVersion"] = meta["resourceVersion"].(string) + "1"
	return app, nil
}
func (f *releaseFake) ClusterObjectsLeft(context.Context, string, string) (bool, error) {
	if f.mode == "unreadable inventory" {
		return false, cloud.ErrClusterLifecycle
	}
	return f.mode == "worker", nil
}
func (f *releaseFake) restart(cfg Config) *Service {
	s := NewWithAPI(f, cfg, "k8s")
	s.CheckRegistered = func(context.Context, cloud.ClusterLifecycle) error {
		if f.mode == "CSI unresolved" || f.mode == "address changed" {
			return cloud.ErrClusterLifecycle
		}
		return nil
	}
	s.ArchiveRegistered = f.ArchiveClusterRelease
	s.LifecycleStore = f
	s.WorkerReleaseGuard = func(_ context.Context, svc, p, id, uid string) error {
		if f.mode == "worker hold" || svc != f.registration.ServiceID || p != f.registration.ProjectID || uid != f.registration.ApplicationUID || id != f.registration.ClusterID {
			return cloud.ErrClusterLifecycle
		}
		return nil
	}
	s.ReleaseRegistered = func(_ context.Context, a cloud.ClusterLifecycle) error {
		if f.mode == "infra" || a.AcceptedAt == nil {
			return cloud.ErrClusterLifecycle
		}
		f.releases++
		return nil
	}
	return s
}

func TestFinalizeLegacyDirectIdentity(t *testing.T) {
	for _, mode := range []string{"ok", "conflicting compute", "foreign service", "replacement", "unreadable"} {
		t.Run(mode, func(t *testing.T) {
			orig, base, a, err := registeredFixture(t, "success")
			if err != nil {
				t.Fatal(err)
			}
			base.registration = nil
			delete(base.apps, a.ArgoNamespace+"/"+a.ClusterID)
			for _, obj := range base.secretObjs {
				delete(dig(obj, "metadata", "annotations").(map[string]any), clusterCreateAnnotation)
			}
			f := &releaseFake{lifecycleFake: base}
			s := NewWithAPI(f, orig.cfg, "k8s")
			s.LifecycleStore = f
			s.OnClusterGone(func(context.Context, string, string, string) error { f.releases++; return nil })
			ns := NamespaceFor(a.ProjectID)
			keeper := f.secretObjs[ns+"/"+MarkerSecretName(a.ClusterID)]
			cloudSecret := f.secretObjs[ns+"/"+CloudSecretName(a.ClusterID)]
			switch mode {
			case "conflicting compute":
				dig(cloudSecret, "metadata", "annotations").(map[string]any)[annotationComputeService] = "other"
			case "foreign service":
				dig(cloudSecret, "metadata", "labels").(map[string]any)[LabelService] = "other"
			case "replacement":
				keeper = map[string]any{"metadata": map[string]any{"namespace": ns, "name": MarkerSecretName(a.ClusterID), "uid": "old", "resourceVersion": "1"}}
			case "unreadable":
				f.mode = "marker unreadable"
			}
			err = s.releaseLegacy(t.Context(), a.ProjectID, a.ClusterID, a.ComputeID, keeper)
			if mode == "ok" {
				if err != nil || f.releases != 1 || len(f.secretObjs) != 0 {
					t.Fatal(err, f.releases)
				}
				return
			}
			if err == nil || f.releases != 0 || len(f.deleted) != 0 {
				t.Fatal("uncertain legacy keeper released")
			}
		})
	}
}

func TestRegisteredClusterInterruptedRelease(t *testing.T) {
	original, base, a, err := registeredFixture(t, "success")
	if err != nil {
		t.Fatal(err)
	}
	f := &releaseFake{lifecycleFake: base, mode: "lost delete"}
	s := f.restart(original.cfg)
	if registered, err := s.DeleteClusterRow(t.Context(), a.ProjectID, &f.row); !registered || err == nil || f.registration.DeleteID == "" || f.deletes != 1 || f.registration.AcceptedAt != nil {
		t.Fatalf("after dispatch: %v %v %+v", registered, err, f.registration)
	}
	step := func(mode string, wantErr, done bool) {
		t.Helper()
		f.mode = mode
		s = f.restart(original.cfg)
		n, err := s.FinalizeAllOrphans(t.Context())
		if (err != nil) != wantErr || (n == 0) != done || f.archived != done || f.deletes != 1 {
			t.Fatalf("mode=%s n=%d err=%v archived=%v deletes=%d", mode, n, err, f.archived, f.deletes)
		}
	}
	step("accept", true, false)
	if f.registration.AcceptedAt != nil {
		t.Fatal("lost acceptance commit")
	}
	step("list failed", true, false) // direct reads still recover the original acceptance
	if f.registration.AcceptedAt == nil || f.registration.AcceptedAt.Format(time.RFC3339) != "2026-12-30T12:01:02Z" {
		t.Fatal("wrong original acceptance time")
	}
	delete(f.apps, a.ArgoNamespace+"/"+a.ClusterID)
	step("worker", false, false)
	step("worker hold", true, false)
	step("unreadable inventory", true, false)
	step("infra", true, false)
	if len(f.deleted) != 0 || f.releases != 0 {
		t.Fatalf("premature cleanup: %v", f.deleted)
	}
	step("receipt", true, false)
	if f.registration.ReleasedAt != nil || len(f.secretObjs) != 1 {
		t.Fatal("lost final marker before receipt")
	}
	step("released", false, false)
	if f.registration.ReleasedAt == nil || len(f.secretObjs) != 1 {
		t.Fatal("receipt not durable before marker")
	}
	step("marker unreadable", true, false)
	step("address changed", true, false)
	step("worker hold", true, false)
	step("marker finalizer", false, false)
	step("archive", true, false)
	if len(f.secretObjs) != 0 {
		t.Fatal("marker should already be absent")
	}
	step("restart without marker", false, true)
}

func TestRegisteredClusterIntentRechecksClaims(t *testing.T) {
	original, base, a, err := registeredFixture(t, "success")
	if err != nil {
		t.Fatal(err)
	}
	f := &releaseFake{lifecycleFake: base, mode: "address changed"}
	if err = f.BeginClusterDelete(t.Context(), *a, "intent"); err != nil {
		t.Fatal(err)
	}
	s := f.restart(original.cfg)
	if done, err := s.FinalizeCluster(t.Context(), a.ProjectID, a.ClusterID); err == nil || done || f.deletes != 0 {
		t.Fatal("stale intent dispatched", done, err)
	}
	if dig(f.apps[a.ArgoNamespace+"/"+a.ClusterID], "metadata", "annotations", clusterDeleteAnnotation) != nil {
		t.Fatal("patched application after failed preflight")
	}
}

func TestRegisteredClusterOwnership(t *testing.T) {
	for _, mode := range []string{"worker hold", "marker replaced", "wrong service", "wrong target", "wrong compute", "intent", "unconfirmed", "wrong row", "CSI unresolved", "address changed", "wrong chart"} {
		t.Run(mode, func(t *testing.T) {
			original, base, a, err := registeredFixture(t, "success")
			if err != nil {
				t.Fatal(err)
			}
			f := &releaseFake{lifecycleFake: base, mode: mode}
			s := f.restart(original.cfg)
			marker := f.secretObjs[NamespaceFor(a.ProjectID)+"/"+MarkerSecretName(a.ClusterID)]["metadata"].(map[string]any)
			switch mode {
			case "wrong chart":
				dig(f.apps[a.ArgoNamespace+"/"+a.ClusterID], "spec", "source").(map[string]any)["chart"] = "unrelated"
			case "marker replaced":
				marker["uid"] = "other"
			case "wrong service":
				marker["labels"].(map[string]any)[LabelService] = "other"
			case "wrong target":
				f.bad = "target"
			case "wrong compute":
				marker["annotations"].(map[string]any)[annotationComputeService] = "other"
			case "unconfirmed":
				a.ApplicationUID = ""
			case "wrong row":
				f.row.ID = "other"
			}
			if _, err := s.DeleteClusterRow(t.Context(), a.ProjectID, &f.row); err == nil || f.registration.DeleteID != "" || f.deletes != 0 || len(f.deleted) != 0 {
				t.Fatalf("unexpected write: %v %+v", err, f.registration)
			}
		})
	}
}
