package platformlife

// objectstore_off.go — when an apply's settings turn the object store off with the operator's deleteData approval
// (DeleteDataApproval), the run deletes what the store feature built before it reconciles anything else:
//
//   - the store Applications on the seed's ArgoCD (pc-platform-objectstore, pc-platform-objectstore-internal and
//     pc-platform-services-gateway) with ArgoCD's resources finalizer, so the cascade removes their Deployments,
//     Services and ConfigMaps; the PVCs carry helm.sh/resource-policy keep and stay;
//   - the recorded store volumes with the CSI token, by their exact handles (deleteRecordedVolumes);
//   - the store's records in status: its component rows, volumes and the claim journal.
//
// The provider of the tenants' store is disabled first. The customers' bucket rows end with the write that drops the
// records (Runner.DataGone), and not before: the buckets may still be there.
//
// A Remove deletes the recorded store volumes like every recorded volume (deleteVolumes); the store Applications
// stay on the seed until the seed VM goes. The approval never enables or manages a store: a run with the store
// feature on is refused whatever the approval says.

import (
	"context"
	"maps"
	"slices"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
)

// A switch-off before v0.18.1 dropped the records but kept the roots and left the provider on. Another approved apply
// can still identify it by its key (GaveConnection) and end the buckets.
func (x *acq) storeOffWanted() bool {
	return x.run.Kind == RunApply && x.run.DeleteData && !x.in.Spec.ObjectStore.enabled() && (x.in.ObjectStoreBlocked() || x.sec.StoreRoots != nil)
}

// storeApps are the Applications the store feature renders: the BOM's components of feature objectstore, the
// services gateway, and any store component a run recorded (a BOM without the store declared leaves the defaults).
func (x *acq) storeApps() []string {
	names := map[string]bool{objectStoreTenant: true, objectStoreInternal: true, servicesGateway: true}
	if x.full != nil {
		for _, c := range x.full.Components {
			if c.Cluster == ClusterWorkload && (c.Feature == FeatureObjectStore || c.Name == servicesGateway) {
				names[c.Name] = true
			}
		}
	}
	for _, c := range x.in.Status.Components {
		if isStoreComponent(c.Name) {
			names[c.Name] = true
		}
	}
	return slices.Sorted(maps.Keys(names))
}

// storeOff runs at the start of stage cluster, where the seed's ArgoCD answers. Nothing happens unless
// storeOffWanted. It waits until ArgoCD has deleted every store Application, then deletes the recorded store
// volumes and drops the store records; the store components then leave the render and no later stage sees them.
func (x *acq) storeOff(ctx context.Context, seed *kamajik8s.Client) error {
	if !x.storeOffWanted() {
		return nil
	}
	// Before the first delete, so that the portal makes no bucket there any more. By its kind: a run that stopped in stage
	// register has a row that status.providers does not name. Nothing gives the row its status back but an install that
	// builds the stores again.
	if err := x.check(ctx); err != nil {
		return err
	}
	took, err := x.r.Disable(ctx, x.in, x.sec, StoreProvider)
	if err != nil {
		return err
	}
	for _, name := range x.storeApps() {
		appName := ClusterName + "-" + name
		app, err := seed.GetApplication(ctx, argoNamespace, appName)
		if err != nil && !kamajik8s.NotFound(err) {
			return classify(CodeSeedAPIUnreachable, err)
		}
		if app == nil {
			continue
		}
		if str(app, "metadata", "deletionTimestamp") == "" {
			if err := x.check(ctx); err != nil {
				return err
			}
			patch := map[string]any{"metadata": map[string]any{"finalizers": []any{resourcesFinalizer}}}
			if _, err := seed.MergePatchCR(ctx, argoGroup, argoVersion, "applications", argoNamespace, appName, patch); err != nil {
				return classify(CodeSeedAPIUnreachable, err)
			}
			if err := seed.DeleteApplication(ctx, argoNamespace, appName); err != nil && !kamajik8s.NotFound(err) {
				return classify(CodeSeedAPIUnreachable, err)
			}
		} else if str(app, "metadata", "annotations", refreshAnnotation) == "" {
			if err := x.check(ctx); err != nil {
				return err
			}
			patch := map[string]any{"metadata": map[string]any{"annotations": map[string]any{refreshAnnotation: "normal"}}}
			if _, err := seed.MergePatchCR(ctx, argoGroup, argoVersion, "applications", argoNamespace, appName, patch); err != nil {
				return classify(CodeSeedAPIUnreachable, err)
			}
		}
		return waiting(CodeMachineDeleteStuck, "Object storage is switched off with the deleteData approval: ArgoCD is deleting what Application %s deployed, and the run goes on when it is gone.", appName)
	}
	var vols []Volume
	for _, v := range x.in.Status.Volumes {
		if isStoreComponent(v.Component) {
			vols = append(vols, v)
		}
	}
	if err := x.deleteRecordedVolumes(ctx, vols); err != nil {
		return err
	}
	if !x.in.ObjectStoreBlocked() && len(took) == 0 {
		return nil
	}
	return x.write(ctx, false, func(_ *Run, in *Installation, _ *Secrets) { in.Status.dropStoreRecords() }, x.dataGone(took))
}
