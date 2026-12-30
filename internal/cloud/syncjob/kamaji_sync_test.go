package syncjob

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
)

// A kubernetes service toggle off in the region hides the product; clusters that exist keep running, so the sync still
// reconciles them (vanished rows and obsolete MachineDeployments are not left to a read).
func TestKamajiSyncRunsWhenTheKubernetesServiceToggleIsOff(t *testing.T) {
	called := 0
	j := &Job{
		log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		kamajiFor: func(*externalservice.ExternalService) (*kamaji.Service, error) {
			called++
			return nil, errors.New("not built in this test")
		},
	}
	es := &externalservice.ExternalService{ID: "k8s", Type: externalservice.TypeCloud, Status: externalservice.StatusPublic,
		Config: map[string]any{"provider": "kamaji", "region": "r1", "services": map[string]any{"kubernetes": map[string]any{"r1": false}}}}
	p := &project.Project{ID: "p1", Status: project.StatusEnabled}
	if n := j.syncKamajiService(context.Background(), p, es); n != 0 {
		t.Fatalf("changes = %d, want 0", n)
	}
	if called != 1 {
		t.Fatalf("kamaji factory called %d times, want 1: the off toggle skipped the sync", called)
	}
}

// A disabled project's Kubernetes clusters are still reconciled (they keep running); other provider kinds and disabled
// providers are not read for it.
func TestDisabledProjectReconcilesOnlyEnabledKamajiProviders(t *testing.T) {
	called := 0
	j := &Job{
		log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		kamajiFor: func(*externalservice.ExternalService) (*kamaji.Service, error) {
			called++
			return nil, errors.New("not built in this test")
		},
	}
	services := map[string]*externalservice.ExternalService{
		"k8s": {ID: "k8s", Type: externalservice.TypeCloud, Status: externalservice.StatusPublic,
			Config: map[string]any{"provider": "kamaji", "region": "r1"}},
		"pve": {ID: "pve", Type: externalservice.TypeCloud, Status: externalservice.StatusPublic,
			Config: map[string]any{"provider": "proxmox", "region": "r1"}},
		"off": {ID: "off", Type: externalservice.TypeCloud, Status: externalservice.StatusDisabled,
			Config: map[string]any{"provider": "kamaji", "region": "r1"}},
	}
	j.kamajiRows = func(context.Context, string, string) ([]cloud.CloudResource, error) {
		return []cloud.CloudResource{{ExternalID: "pc-c-1", Type: cloud.TypeKubernetesCluster}}, nil
	}
	p := project.Project{ID: "p1", Status: project.StatusDisabled, Services: []any{
		map[string]any{"serviceId": "k8s"}, map[string]any{"serviceId": "pve"}, map[string]any{"serviceId": "off"},
	}}
	if n := j.syncDisabledKamajiProjects(context.Background(), []project.Project{p}, services, true); n != 0 {
		t.Fatalf("changes = %d, want 0", n)
	}
	if called != 1 {
		t.Fatalf("kamaji factory called %d times, want 1 (only the enabled kamaji provider)", called)
	}
	for _, status := range []string{project.StatusEnabled, project.StatusScheduledForDeletion, project.StatusDeleteInProgress, project.StatusDeleted, ""} {
		p.Status = status
		j.syncDisabledKamajiProjects(t.Context(), []project.Project{p}, services, false)
	}
	if called != 1 {
		t.Fatal("disabled-project pass also touched active or deleting projects")
	}
}

type cleanupFixture struct {
	updates, archives []string
}

func (f *cleanupFixture) UpdateIfUnchanged(_ context.Context, old, next *cloud.CloudResource) (bool, error) {
	if old.ID == "registered" && (next.ObservedClusterUID != "app" || next.ObservedClusterTarget.Epoch != "epoch") {
		return false, errors.New("lost provider generation")
	}
	if old.ID != next.ID || old.ServiceID != next.ServiceID || old.Data["status"] != "old" || next.Data["status"] != "new" {
		return false, errors.New("lost original snapshot or changed identity")
	}
	f.updates = append(f.updates, old.ID)
	return old.ID != "removed-during-list", nil
}

func (f *cleanupFixture) DeleteAndArchiveIfUnchanged(_ context.Context, old *cloud.CloudResource, _ time.Time) (bool, error) {
	if old.ID == "held" {
		return false, cloud.ErrClusterLifecycle
	}
	f.archives = append(f.archives, old.ID)
	return true, nil
}

func TestDisabledProjectKamajiCleanupRetainsRegistration(t *testing.T) {
	row := func(id string) cloud.CloudResource {
		return cloud.CloudResource{ID: id, ExternalID: id, ProjectID: "p", ServiceID: "k", Type: cloud.TypeKubernetesCluster, Data: map[string]any{"status": "old"}}
	}
	before := []cloud.CloudResource{row("held"), row("registered"), row("gone")}
	item := row("registered")
	item.Data["status"] = "new"
	item.ObservedClusterUID = "app"
	item.ObservedClusterTarget.Epoch = "epoch"
	f := new(cleanupFixture)
	n, err := applyKamajiCleanup(t.Context(), f, before, []cloud.CloudResource{item}, time.Now(), 0)
	if err != nil || n != 1 || len(f.archives) != 1 || f.archives[0] != "gone" {
		t.Fatalf("n=%d err=%v operations=%+v", n, err, f)
	}
}

func TestDisabledProjectKamajiCleanupUsesOnlyOriginalRows(t *testing.T) {
	now := time.Now().UTC()
	row := func(id string) cloud.CloudResource {
		return cloud.CloudResource{ID: id, ExternalID: id, Type: cloud.TypeKubernetesCluster, ServiceID: "svc", ProjectID: "p", Data: map[string]any{"status": "old"}}
	}
	before := []cloud.CloudResource{row("kept"), row("removed-during-list"), row("gone"), row("young"), row("foreign")}
	before[3].CreatedAt = &now
	list := []cloud.CloudResource{row("kept"), row("removed-during-list"), row("new"), row("foreign")}
	for i := range list {
		list[i].Data["status"] = "new"
	}
	list[3].ProjectID = "another"
	f := new(cleanupFixture)
	n, err := applyKamajiCleanup(t.Context(), f, before, list, now, 2*time.Minute)
	if err != nil || n != 1 || len(f.updates) != 2 || f.updates[0] != "kept" || f.updates[1] != "removed-during-list" || len(f.archives) != 1 || f.archives[0] != "gone" {
		t.Fatalf("cleanup n=%d err=%v writes=%+v", n, err, f)
	}
	if _, err := applyKamajiCleanup(t.Context(), f, before, append(list, list[0]), now, 2*time.Minute); err == nil || len(f.updates) != 2 || len(f.archives) != 1 {
		t.Fatal("duplicate list should not change any row")
	}
}

// The disabled-project cleanup skips the provider when its cached rows cannot be read or there are none, and reports a
// factory failure without inventing progress.
func TestDisabledProjectKamajiCleanupFailureBranches(t *testing.T) {
	es := &externalservice.ExternalService{ID: "k8s", Type: externalservice.TypeCloud, Status: externalservice.StatusPublic,
		Config: map[string]any{"provider": "kamaji", "region": "r1"}}
	p := project.Project{ID: "p1", Status: project.StatusDisabled, Services: []any{map[string]any{"serviceId": "k8s"}}}
	for _, c := range []struct {
		name    string
		rows    func(context.Context, string, string) ([]cloud.CloudResource, error)
		factory bool
	}{
		{"cached rows cannot be read", func(context.Context, string, string) ([]cloud.CloudResource, error) {
			return nil, errors.New("database down")
		}, false},
		{"no cached rows", func(context.Context, string, string) ([]cloud.CloudResource, error) {
			return nil, nil
		}, false},
		{"factory fails for an existing row", func(context.Context, string, string) ([]cloud.CloudResource, error) {
			return []cloud.CloudResource{{ExternalID: "pc-c-1"}}, nil
		}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			called := false
			j := &Job{
				log:        slog.New(slog.NewTextHandler(io.Discard, nil)),
				kamajiRows: c.rows,
				kamajiFor: func(*externalservice.ExternalService) (*kamaji.Service, error) {
					called = true
					return nil, errors.New("kubeconfig unavailable")
				},
			}
			if n := j.syncDisabledKamajiProjects(context.Background(), []project.Project{p}, map[string]*externalservice.ExternalService{"k8s": es}, true); n != 0 {
				t.Fatalf("changes = %d, want 0", n)
			}
			if called != c.factory {
				t.Fatalf("kamaji factory called = %v, want %v", called, c.factory)
			}
		})
	}
}
