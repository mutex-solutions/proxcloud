package syncjob

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"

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
