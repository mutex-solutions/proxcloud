package project

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dbaas"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// #721: repeated database lists for one project share the list's read-through, as the sandbox list's does
// (TestSandboxListRefreshInterval): lists return the cached rows while a pass runs and for the interval after it,
// while a read of one database still attempts its own provider. The contrast with the sandbox is the point: before
// the interval, every list of the project reconciled every database service, however often the console polled it.
func TestDbaasListRefreshInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		attempts := 0
		h := &Handler{dbaasFor: func(*externalservice.ExternalService) (*dbaas.Service, error) {
			attempts++
			return nil, errors.New("provider unavailable")
		}}
		p := &Project{ID: "p1", Services: []any{map[string]any{"serviceId": "db1"}}}
		es := &externalservice.ExternalService{ID: "db1", Config: map[string]any{"provider": "dbaas"}}
		get := func(_ context.Context, _ string) (*externalservice.ExternalService, error) { return es, nil }
		started, release := make(chan struct{}), make(chan struct{})
		go h.refreshDbaasClusters(ctx, p, func(ctx context.Context, id string) (*externalservice.ExternalService, error) {
			close(started)
			<-release
			return get(ctx, id)
		})
		<-started
		time.Sleep(2 * dbaasListRefreshInterval) // a slow pass still owns the project
		h.refreshDbaasClusters(ctx, p, get)
		if attempts != 0 {
			t.Fatal("a second list started while the first was running")
		}
		h.refreshDbaasClusters(ctx, &Project{ID: "p2", Services: p.Services}, get)
		if attempts != 1 {
			t.Fatal("another project on the same service was throttled")
		}
		close(release)
		synctest.Wait()
		// A detail read still attempts its own provider during the failed list's cooldown.
		row := &cloud.CloudResource{ID: "row", Type: cloud.TypeDatabaseCluster, ProjectID: p.ID, ServiceID: es.ID}
		if got := h.readListedResource(ctx, p, es, row, func(context.Context, string) (*cloud.CloudResource, error) { return row, nil }); got != row || attempts != 3 {
			t.Fatal("list cooldown affected detail read")
		}
		time.Sleep(dbaasListRefreshInterval - time.Nanosecond)
		h.refreshDbaasClusters(ctx, p, get)
		if attempts != 3 {
			t.Fatal("list started during cooldown")
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		h.refreshDbaasClusters(ctx, p, get)
		if attempts != 4 {
			t.Fatal("duplicate list extended the cooldown")
		}
	})
}