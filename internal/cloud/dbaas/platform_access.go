package dbaas

import (
	"context"
	"fmt"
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

// Only the scheduled sync opts in. A merge patch updates just these lists on the revision
// we compared. It cannot recreate a deleted Application or terminate an Argo operation.
func (p *DatabaseSyncProvider) syncPlatformAccess(ctx context.Context, app map[string]any) error {
	network, _ := appValues(app)["network"].(map[string]any)
	client := ClientAllowedCIDRs(network)
	stored, ok := network["allowedCidrs"].([]any)
	if !ok || client == nil {
		return nil // never open an unreadable restriction
	}
	next := map[string]any{}
	SetAllowedCIDRs(next, client, p.PlatformCIDRs)
	if reflect.DeepEqual(stored, next["allowedCidrs"]) {
		return nil
	}
	if accessBusy(app) {
		return nil
	}
	uid, rv := digStr(app, "metadata", "uid"), digStr(app, "metadata", "resourceVersion")
	if uid == "" || rv == "" || rv == "0" || !managedBy(app) || digStr(app, "metadata", "labels", LabelProject) != p.projectID ||
		digStr(app, "metadata", "labels", LabelService) != p.svc.serviceID {
		return fmt.Errorf("missing application identity or revision")
	}
	patch := map[string]any{
		"metadata": map[string]any{"uid": uid, "resourceVersion": rv},
		"spec":     map[string]any{"source": map[string]any{"helm": map[string]any{"valuesObject": map[string]any{"network": next}}}},
	}
	_, err := p.svc.api.MergePatchCR(ctx, "argoproj.io", "v1alpha1", "applications", p.svc.cfg.ArgoNamespace, digStr(app, "metadata", "name"), patch)
	if err == nil {
		network["clientAllowedCidrs"], network["allowedCidrs"] = client, next["allowedCidrs"]
	}
	return err
}
