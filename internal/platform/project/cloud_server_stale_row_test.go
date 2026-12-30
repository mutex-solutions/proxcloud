package project

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

type fakePVEStaleRowStore struct {
	service, externalID string
	row                 *cloud.CloudResource
	readErr             error
	archived            []*cloud.CloudResource
}

func (s *fakePVEStaleRowStore) FindByServiceIDAndExternalID(_ context.Context, serviceID, externalID string) (*cloud.CloudResource, error) {
	s.service, s.externalID = serviceID, externalID
	return s.row, s.readErr
}

func (s *fakePVEStaleRowStore) DeleteAndArchive(_ context.Context, row *cloud.CloudResource, _ time.Time) error {
	s.archived = append(s.archived, row)
	return nil
}

func TestPVEArchiveStaleRowUsesVMIDAndCreateCutoff(t *testing.T) {
	start := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	old, fresh := start.Add(-time.Second), start.Add(time.Second)
	newRow := &cloud.CloudResource{ID: "new", ProjectID: "b", ServiceID: "svc", ExternalID: "101", Type: cloud.TypeServer}
	prior := func(date *time.Time) *cloud.CloudResource {
		return &cloud.CloudResource{ID: "previous", ProjectID: "a", ServiceID: "svc", ExternalID: "101", Type: cloud.TypeServer, CreatedAt: date}
	}
	for _, tt := range []struct {
		name   string
		row    *cloud.CloudResource
		err    error
		retire bool
	}{
		{"older row of a previous VM", prior(&old), nil, true},
		{"legacy row without timestamp", prior(nil), nil, true},
		{"row at build start", prior(&start), nil, false},
		{"younger row observed by sampler", prior(&fresh), nil, false},
		{"no stored row", nil, nil, false},
		{"failed lookup", prior(&old), errors.New("unavailable"), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store := &fakePVEStaleRowStore{row: tt.row, readErr: tt.err}
			archiveStalePVERow(t.Context(), store, newRow, start)
			if store.service != newRow.ServiceID || store.externalID != newRow.ExternalID {
				t.Errorf("looked up %s/%s instead of the assigned VMID", store.service, store.externalID)
			}
			if tt.retire {
				if len(store.archived) != 1 || store.archived[0] != tt.row {
					t.Fatalf("archived %+v, want exactly the previous VM's row", store.archived)
				}
			} else if len(store.archived) != 0 {
				t.Fatalf("archived %+v, want nothing", store.archived)
			}
		})
	}
}
