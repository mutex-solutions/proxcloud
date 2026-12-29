package dbaas

import (
	"context"
	"fmt"
	"log/slog"
	"reflect"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

func ClientAllowedCIDRs(network map[string]any) []any {
	return cloud.ClientAllowedCIDRs(network, "allowedCidrs")
}

func SetAllowedCIDRs(network map[string]any, client []any, platform []string) {
	cloud.SetAllowedCIDRs(network, "allowedCidrs", client, platform)
}

func accessBusy(app map[string]any) bool {
	phase := digStr(app, "status", "operationState", "phase")
	return app["operation"] != nil || phase == "Running" || phase == "Terminating" || !changeApplied(app)
}

// SyncPlatformAccess updates existing databases independently of inventory: disabling a project or offering does not
// stop its databases. An empty list removes the maintenance grants.
func (s *Service) SyncPlatformAccess(ctx context.Context, cidrs []string) error {
	apps, err := s.api.ListApplications(ctx, s.cfg.ArgoNamespace, LabelService+"="+s.serviceID+","+LabelManagedBy+"="+ManagedByValue)
	if err != nil {
		return err
	}
	for _, app := range apps {
		id := digStr(app, "metadata", "name")
		if id == "" || dig(app, "metadata", "deletionTimestamp") != nil {
			continue
		}
		if err := s.syncPlatformAccess(ctx, app, id, cidrs); err != nil {
			slog.WarnContext(ctx, "dbaas: platform addresses wait for the next sync", "database", id, "err", err)
		}
	}
	return ctx.Err()
}

// A merge patch updates just these lists on the revision we compared. It cannot recreate a deleted Application or
// terminate an Argo operation.
func (s *Service) syncPlatformAccess(ctx context.Context, app map[string]any, id string, cidrs []string) error {
	network, _ := appValues(app)["network"].(map[string]any)
	client := ClientAllowedCIDRs(network)
	stored, ok := network["allowedCidrs"].([]any)
	if !ok || client == nil {
		return nil // never open an unreadable restriction
	}
	next := map[string]any{}
	SetAllowedCIDRs(next, client, cidrs)
	if reflect.DeepEqual(stored, next["allowedCidrs"]) {
		return nil
	}
	if accessBusy(app) {
		return nil
	}
	uid, rv := digStr(app, "metadata", "uid"), digStr(app, "metadata", "resourceVersion")
	if uid == "" || rv == "" || rv == "0" || !managedBy(app) || digStr(app, "metadata", "labels", LabelProject) == "" ||
		digStr(app, "metadata", "labels", LabelService) != s.serviceID {
		return fmt.Errorf("missing application identity or revision")
	}
	patch := map[string]any{
		"metadata": map[string]any{"uid": uid, "resourceVersion": rv},
		"spec":     map[string]any{"source": map[string]any{"helm": map[string]any{"valuesObject": map[string]any{"network": next}}}},
	}
	_, err := s.api.MergePatchCR(ctx, "argoproj.io", "v1alpha1", "applications", s.cfg.ArgoNamespace, id, patch)
	return err
}
