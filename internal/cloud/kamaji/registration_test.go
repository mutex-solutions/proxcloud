package kamaji

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

type lifecycleFake struct {
	*fakeAPI
	row          cloud.CloudResource
	registration *cloud.ClusterLifecycle
	bad          string
	posted       int
}

func (f *lifecycleFake) CheckClusterName(_ context.Context, id string) error {
	if f.bad == "retired" || f.registration != nil && f.registration.ClusterID == id {
		return cloud.ErrClusterLifecycle
	}
	return nil
}
func (f *lifecycleFake) ClusterObjectsLeft(context.Context, string, string) (bool, error) {
	return false, nil
}

func (f *lifecycleFake) ReserveCluster(_ context.Context, a cloud.ClusterLifecycle, row cloud.CloudResource) error {
	if f.bad == "reserve" || f.posted != 0 {
		return cloud.ErrClusterLifecycle
	}
	f.row, f.registration = row, &a
	return nil
}
func (f *lifecycleFake) LookupClusterLifecycle(context.Context, string, string, string) (*cloud.ClusterLifecycle, error) {
	return f.registration, nil
}
func (f *lifecycleFake) GetNamespace(ctx context.Context, name string) (map[string]any, error) {
	if name != "argocd" {
		return f.fakeAPI.GetNamespace(ctx, name)
	}
	uid := "namespace-uid"
	if f.bad == "target" {
		uid = "replacement"
	}
	return map[string]any{"kind": "Namespace", "apiVersion": "v1", "metadata": map[string]any{"name": name, "uid": uid}}, nil
}
func (f *lifecycleFake) CreateManagedObject(_ context.Context, obj map[string]any) (map[string]any, error) {
	if f.registration == nil {
		return nil, errors.New("POST before reservation")
	}
	f.posted++
	b, _ := json.Marshal(obj)
	var created map[string]any
	if err := json.Unmarshal(b, &created); err != nil {
		return nil, err
	}
	meta := created["metadata"].(map[string]any)
	k := meta["namespace"].(string) + "/" + meta["name"].(string)
	meta["uid"], meta["resourceVersion"] = "uid-"+k, "1"
	if created["kind"] == "Secret" {
		f.secretObjs[k] = created
	} else {
		f.apps[k] = created
		switch f.bad {
		case "lost":
			return nil, errors.New("lost response")
		case "wrong owner":
			meta["labels"].(map[string]any)[LabelProject] = "other"
		case "missing UID":
			delete(meta, "uid")
		case "wrong destination":
			dig(created, "spec", "destination").(map[string]any)["namespace"] = "pc-other"
		}
	}
	return created, nil
}

func registeredFixture(t *testing.T, mode string) (*Service, *lifecycleFake, *cloud.ClusterLifecycle, error) {
	t.Helper()
	f := &lifecycleFake{fakeAPI: newFakeAPI(), bad: mode}
	cfg := testCfg()
	cfg.Lifecycle = &cloud.DatabaseTarget{Target: "mgmt", Epoch: "epoch", ArgoNamespaceUID: "namespace-uid"}
	s := NewWithAPI(f, cfg, "k8s")
	s.LifecycleStore = f
	spec := testSpec()
	spec.Infra.Pool, spec.Infra.Bridge = "pc-p1", "net"
	a, err := s.RegisterCluster(t.Context(), spec, "compute", "pc-p1", "net", "az1")
	if err != nil {
		return s, f, a, err
	}
	data, err := s.CreateCluster(t.Context(), spec, ClusterSecrets{ComputeServiceID: "compute", Cloud: map[string]string{"url": "fixture"}, Registration: a})
	if err == nil {
		f.row.Data = data
		f.registration = a
	}
	return s, f, a, err
}

func TestClusterRegistration(t *testing.T) {
	for _, mode := range []string{"success", "reserve", "target", "lost", "wrong owner", "wrong destination", "missing UID"} {
		t.Run(mode, func(t *testing.T) {
			s, f, a, err := registeredFixture(t, mode)
			if mode == "success" {
				if err != nil || !a.Confirmed() || f.posted != 3 || a.RowID != f.row.ID {
					t.Fatalf("registration: %+v %v", a, err)
				}
				return
			}
			if err == nil {
				t.Fatal("accepted ambiguous create")
			}
			if mode == "reserve" || mode == "target" {
				if f.posted != 0 {
					t.Fatal("write before reservation")
				}
				return
			}
			if f.registration.Confirmed() || digStr(f.row.Data, "cluster", "status") != "CREATE_UNCONFIRMED" {
				t.Fatal("published unproven generation")
			}
			if err := s.AbandonCluster(t.Context(), "p1", a.ClusterID, "compute"); err == nil || len(f.deleted) != 0 {
				t.Fatal("abandoned uncertain create")
			}
		})
	}
}

func TestClusterRegistrationLegacyIdentity(t *testing.T) {
	spec := testSpec()
	f := &lifecycleFake{fakeAPI: newFakeAPI(), bad: "retired"}
	s := NewWithAPI(f, testCfg(), "other-service")
	s.LifecycleStore = f
	if _, err := s.CreateCluster(t.Context(), spec, ClusterSecrets{ComputeServiceID: "compute"}); !errors.Is(err, cloud.ErrClusterLifecycle) {
		t.Fatal(err)
	}
	for _, fn := range []func() error{
		func() error { return s.RecordCluster(t.Context(), spec.ProjectID, spec.ID, "compute") },
		func() error { return s.AbandonCluster(t.Context(), spec.ProjectID, spec.ID, "compute") },
		func() error { return s.DeleteCluster(t.Context(), spec.ProjectID, spec.ID) },
	} {
		if err := fn(); !errors.Is(err, cloud.ErrClusterLifecycle) {
			t.Fatal(err)
		}
	}
	if len(f.deleted)+len(f.apps)+len(f.secretObjs) != 0 {
		t.Fatal("legacy path touched a registered identity")
	}
	s.AppLock = func(_ context.Context, name string, _, _ time.Duration) (context.Context, func(), bool, error) {
		if name != "k8s-create-"+spec.ID {
			t.Fatalf("lock is not global: %s", name)
		}
		return nil, nil, false, nil
	}
	if _, _, err := s.HoldCreate(t.Context(), spec.ID); err == nil {
		t.Fatal("ignored busy creation lock")
	}
}

func TestClusterRegistrationTargetChanged(t *testing.T) {
	s, f, a, err := registeredFixture(t, "success")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.liveApp(t.Context(), a.ClusterID); err != nil {
		t.Fatal(err)
	}
	f.bad = "target"
	if _, err = s.liveApp(t.Context(), a.ClusterID); !errors.Is(err, cloud.ErrClusterLifecycle) {
		t.Fatal(err)
	}
}

func TestClusterWorkerReleaseGuard(t *testing.T) {
	f := newFakeAPI()
	s := NewWithAPI(f, testCfg(), "k8s")
	spec := testSpec()
	if _, err := s.CreateCluster(t.Context(), spec, ClusterSecrets{ComputeServiceID: "compute"}); err != nil {
		t.Fatal(err)
	}
	blocked := errors.New("worker hold unknown")
	s.WorkerReleaseGuard = func(context.Context, string, string, string, string) error { return blocked }
	if err := s.DeleteCluster(t.Context(), spec.ProjectID, spec.ID); !errors.Is(err, blocked) {
		t.Fatal(err)
	}
	if err := s.AbandonCluster(t.Context(), spec.ProjectID, spec.ID, "compute"); !errors.Is(err, blocked) {
		t.Fatal(err)
	}
	if done, err := s.FinalizeCluster(t.Context(), spec.ProjectID, spec.ID); done || !errors.Is(err, blocked) {
		t.Fatal(done, err)
	}
	delete(f.apps, "argocd/"+spec.ID)
	if n, err := s.FinalizeAllOrphans(t.Context()); n != 1 || !errors.Is(err, blocked) || len(f.deleted) != 0 {
		t.Fatalf("pending=%d err=%v deletes=%v", n, err, f.deleted)
	}
}
