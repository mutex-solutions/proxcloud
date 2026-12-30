package project

import (
	"context"
	"errors"
	"testing"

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
