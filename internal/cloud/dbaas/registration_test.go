package dbaas

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

type registrationFixture struct {
	*fakeAPI
	cleanupMemory
	mode                    string
	request                 cloud.DatabaseRegistration
	issuedApp, issuedMarker string
	order                   []string
}

func (f *registrationFixture) GetCR(context.Context, string, string, string, string, string) (map[string]any, error) {
	return nil, nil
}
func (f *registrationFixture) DatabaseObjectsLeft(context.Context, string, string) (bool, error) {
	return false, nil
}

func (f *registrationFixture) ReserveDatabase(_ context.Context, a cloud.DatabaseRegistration, row cloud.CloudResource) error {
	f.order = append(f.order, "reserve")
	if f.mode == "reserve failed" || a.RowID != row.ID || a.OperationID == "" || digStr(row.Data, "database", "status") != "CREATE_UNCONFIRMED" {
		return errors.New("not reserved")
	}
	f.request = a
	return nil
}

func (f *registrationFixture) ConfirmDatabase(_ context.Context, a cloud.DatabaseRegistration, uid, marker string, _ map[string]any) error {
	f.order = append(f.order, "confirm")
	if f.mode == "commit failed" || f.request != a {
		return errors.New("lost commit")
	}
	f.issuedApp, f.issuedMarker = uid, marker
	return nil
}

func (f *registrationFixture) CreateDatabaseObject(_ context.Context, obj map[string]any) (map[string]any, error) {
	kind := digStr(obj, "kind")
	f.order = append(f.order, kind)
	b, _ := json.Marshal(obj)
	var response map[string]any
	if err := json.Unmarshal(b, &response); err != nil {
		return nil, err
	}
	meta := response["metadata"].(map[string]any)
	meta["uid"], meta["resourceVersion"] = kind+"-issued", "71"
	if kind == "Application" {
		switch f.mode {
		case "lost response":
			return nil, errors.New("lost")
		case "different operation":
			meta["annotations"].(map[string]any)[createOperation] = "other"
		case "other service":
			meta["labels"].(map[string]any)[LabelService] = "other"
		case "missing UID":
			delete(meta, "uid")
		case "changed target":
			delete(f.namespaces, "argocd")
		}
	}
	return response, nil
}

func TestRegisteredDatabaseCreation(t *testing.T) {
	for _, mode := range []string{"success", "reserve failed", "lost response", "different operation", "other service", "missing UID", "changed target", "commit failed"} {
		t.Run(mode, func(t *testing.T) {
			f := &registrationFixture{fakeAPI: newFakeAPI(), mode: mode}
			f.namespaces["argocd"] = map[string]any{"kind": "Namespace", "apiVersion": "v1", "metadata": map[string]any{"name": "argocd", "uid": "argo-uid"}}
			cfg := testConfig()
			cfg.Lifecycle = &cloud.DatabaseTarget{Target: "site", Epoch: "registration", ArgoNamespaceUID: "argo-uid"}
			s := NewWithAPI(f, cfg, p8Service)
			s.SetCleanupStore(f)
			row, err := s.CreateRegisteredDatabase(t.Context(), testSpec(EnginePostgreSQL, "17"), "region")
			if mode == "reserve failed" {
				if row != nil || err == nil || !slices.Equal(f.order, []string{"reserve"}) {
					t.Fatalf("sent before commit: %v %v", f.order, err)
				}
				return
			}
			if row == nil || row.ID != f.request.RowID || len(f.order) < 3 || !slices.Equal(f.order[:3], []string{"reserve", "Secret", "Application"}) {
				t.Fatalf("row/order: %v %v", row, f.order)
			}
			if mode == "success" {
				if err != nil || f.issuedApp != "Application-issued" || f.issuedMarker != "Secret-issued" || digStr(row.Data, "database", "status") != "PENDING" {
					t.Fatalf("unconfirmed: %v %v", f.order, err)
				}
			} else if err == nil || f.issuedApp != "" || digStr(row.Data, "database", "status") != "CREATE_UNCONFIRMED" {
				t.Fatalf("adopted: %v %v", f.order, err)
			}
		})
	}
}
