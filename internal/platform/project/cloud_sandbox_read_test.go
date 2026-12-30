package project

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

func TestSandboxDetailRead(t *testing.T) {
	es := &externalservice.ExternalService{ID: "sb2", Config: map[string]any{"provider": "sandbox"}}
	p := &Project{ID: "p", Services: []any{"sb1", es.ID}}
	cached := &cloud.CloudResource{ID: "row", ProjectID: p.ID, ServiceID: es.ID, Type: cloud.TypeSandbox, Data: map[string]any{"status": sandbox.StatusPending}}
	live := *cached
	live.Data = map[string]any{"status": sandbox.StatusRunning}
	other := live
	other.ProjectID = "elsewhere"
	unavailable := errors.New("unavailable")
	for _, tc := range []struct {
		name string
		row  *cloud.CloudResource // what the cache holds after the refresh attempt
		err  error
		want *cloud.CloudResource
	}{
		{"updated", &live, nil, &live}, {"archived", nil, nil, nil},
		{"provider unavailable", cached, nil, cached}, {"cache unavailable", nil, unavailable, cached},
		{"no longer owned", &other, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			refreshes, reads := 0, 0
			h := &Handler{sandboxFor: func(got *externalservice.ExternalService) (*sandbox.Service, error) {
				if got.ID != cached.ServiceID {
					t.Fatalf("asked service %s, want %s", got.ID, cached.ServiceID)
				}
				refreshes++
				return nil, unavailable // the read must still consult the cache
			}}
			got := h.readListedResource(context.Background(), p, es, cached, func(_ context.Context, id string) (*cloud.CloudResource, error) {
				if refreshes != 1 || id != cached.ID {
					t.Fatalf("read row %q after %d refresh attempts", id, refreshes)
				}
				reads++
				return tc.row, tc.err
			})
			if reads != 1 || got != tc.want {
				t.Fatalf("read %d times, got %+v, want %+v", reads, got, tc.want)
			}
		})
	}
}

func TestSandboxListRefreshInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		attempts := 0
		h := &Handler{sandboxFor: func(*externalservice.ExternalService) (*sandbox.Service, error) {
			attempts++
			return nil, errors.New("provider unavailable")
		}}
		p := &Project{ID: "p1", Services: []any{map[string]any{"serviceId": "sb1"}}}
		es := &externalservice.ExternalService{ID: "sb1", Config: map[string]any{"provider": "sandbox"}}
		get := func(context.Context, string) (*externalservice.ExternalService, error) { return es, nil }
		started, release := make(chan struct{}), make(chan struct{})
		go h.refreshSandboxes(ctx, p, func(ctx context.Context, id string) (*externalservice.ExternalService, error) {
			close(started)
			<-release
			return get(ctx, id)
		})
		<-started
		time.Sleep(2 * sandboxListRefreshInterval) // a slow pass still owns the project
		h.refreshSandboxes(ctx, p, get)
		if attempts != 0 {
			t.Fatal("a second list started while the first was running")
		}
		h.refreshSandboxes(ctx, &Project{ID: "p2", Services: p.Services}, get)
		if attempts != 1 {
			t.Fatal("another project on the same service was throttled")
		}
		close(release)
		synctest.Wait()
		// A detail read still attempts its own provider during the failed list's cooldown.
		row := &cloud.CloudResource{ID: "row", Type: cloud.TypeSandbox, ProjectID: p.ID, ServiceID: es.ID}
		if got := h.readListedResource(ctx, p, es, row, func(context.Context, string) (*cloud.CloudResource, error) { return row, nil }); got != row || attempts != 3 {
			t.Fatal("list cooldown affected detail read")
		}
		time.Sleep(sandboxListRefreshInterval - time.Nanosecond)
		h.refreshSandboxes(ctx, p, get)
		if attempts != 3 {
			t.Fatal("list started during cooldown")
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		h.refreshSandboxes(ctx, p, get)
		if attempts != 4 {
			t.Fatal("duplicate list extended the cooldown")
		}
	})
}
