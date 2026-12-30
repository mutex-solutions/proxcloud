package kamaji

import (
	"context"
	"regexp"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

const clusterCreateAnnotation = "proxcloud.io/cluster-create-operation"

var registeredID = regexp.MustCompile(`^pc-c-[0-9a-f]{8}$`)

type LifecycleStore interface {
	CheckClusterName(context.Context, string) error
	ReserveCluster(context.Context, cloud.ClusterLifecycle, cloud.CloudResource) error
	LookupClusterLifecycle(context.Context, string, string, string) (*cloud.ClusterLifecycle, error)
}

type managedCreator interface {
	CreateManagedObject(context.Context, map[string]any) (map[string]any, error)
}

// HoldCreate serializes the legacy marker-to-row window with registration
// on every provider. Neither the gateway nor token names include a service ID.
func (s *Service) HoldCreate(ctx context.Context, id string) (context.Context, func(), error) {
	if s.AppLock == nil {
		return ctx, func() {}, nil
	}
	work, release, held, err := s.AppLock(ctx, "k8s-create-"+id, appLockLease, appLockWait)
	if err != nil {
		return ctx, nil, err
	}
	if !held {
		return ctx, nil, errAppBusy()
	}
	return work, release, nil
}

// Gateway installation and migration cannot replace a registered Secret:
// provisioning is the only operation that records its immutable identity.
func (s *Service) CheckLegacyCluster(ctx context.Context, id string) error {
	if s.LifecycleStore != nil {
		return s.LifecycleStore.CheckClusterName(ctx, id)
	}
	if s.cfg.Lifecycle != nil {
		return cloud.ErrClusterLifecycle
	}
	return ctx.Err()
}

func (s *Service) guardWorkers(ctx context.Context, project, id, uid string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.WorkerReleaseGuard != nil {
		return s.WorkerReleaseGuard(ctx, s.serviceID, project, id, uid)
	}
	return nil // deployments without a physical-worker writer only
}

func (s *Service) checkRegistrationTarget(ctx context.Context) error {
	if s.cfg.Lifecycle == nil || !s.cfg.Lifecycle.Valid() || s.cfg.Defaults.Shared != nil || s.LifecycleStore == nil {
		return cloud.ErrClusterLifecycle
	}
	ns, err := s.api.GetNamespace(ctx, s.cfg.ArgoNamespace)
	if err != nil {
		return err
	}
	if ns["kind"] != "Namespace" || ns["apiVersion"] != "v1" || digStr(ns, "metadata", "name") != s.cfg.ArgoNamespace || digStr(ns, "metadata", "uid") != s.cfg.Lifecycle.ArgoNamespaceUID || dig(ns, "metadata", "deletionTimestamp") != nil {
		return cloud.ErrClusterLifecycle
	}
	return nil
}

func ownedObject(obj map[string]any, a *cloud.ClusterLifecycle, ns, name string) bool {
	return managedBy(obj) && digStr(obj, "metadata", "labels", LabelProject) == a.ProjectID && digStr(obj, "metadata", "labels", LabelService) == a.ServiceID &&
		digStr(obj, "metadata", "name") == name && digStr(obj, "metadata", "namespace") == ns && strings.TrimSpace(digStr(obj, "metadata", "uid")) != "" &&
		digStr(obj, "metadata", "resourceVersion") != "" && digStr(obj, "metadata", "annotations", clusterCreateAnnotation) == a.CreateID
}

func (s *Service) ownedApp(app map[string]any, a *cloud.ClusterLifecycle) bool {
	values, _ := dig(app, "spec", "source", "helm", "valuesObject").(map[string]any)
	project := s.cfg.ArgoProject
	if project == "" {
		project = "proxcloud-k8s"
	}
	return app["kind"] == "Application" && app["apiVersion"] == "argoproj.io/v1alpha1" && ownedObject(app, a, a.ArgoNamespace, a.ClusterID) &&
		digStr(app, "spec", "project") == project && digStr(app, "spec", "source", "repoURL") == s.cfg.ChartRepo &&
		digStr(app, "spec", "source", "chart") == s.cfg.ChartName && dig(app, "spec", "sources") == nil &&
		digStr(app, "metadata", "uid") == a.ApplicationUID && digStr(app, "spec", "destination", "namespace") == NamespaceFor(a.ProjectID) &&
		digStr(app, "spec", "destination", "server") == "https://kubernetes.default.svc" && digStr(values, "cloudCredentialsSecretName") == CloudSecretName(a.ClusterID) &&
		digStr(values, "proxmox", "pool") == a.Pool && digStr(values, "proxmox", "network", "bridge") == a.Bridge
}

// Reserve the original portal identity and create-only marker before acquiring
// addresses or credentials. An uncertain response never authorizes abandon.
func (s *Service) RegisterCluster(ctx context.Context, spec ClusterSpec, compute, pool, bridge, region string) (*cloud.ClusterLifecycle, error) {
	if err := s.checkRegistrationTarget(ctx); err != nil {
		return nil, err
	}
	api, ok := s.api.(managedCreator)
	if !ok || !registeredID.MatchString(spec.ID) || compute == "" || pool == "" || bridge == "" {
		return nil, cloud.ErrClusterLifecycle
	}
	if err := s.guardWorkers(ctx, spec.ProjectID, spec.ID, ""); err != nil {
		return nil, err
	}
	if app, err := s.api.GetApplication(ctx, s.cfg.ArgoNamespace, spec.ID); err != nil || app != nil {
		return nil, cloud.ErrClusterLifecycle
	}
	if err := s.EnsureProjectNamespace(ctx, spec.ProjectID); err != nil {
		return nil, err
	}
	if checker, ok := s.api.(interface {
		ClusterObjectsLeft(context.Context, string, string) (bool, error)
	}); !ok {
		return nil, cloud.ErrClusterLifecycle
	} else if left, err := checker.ClusterObjectsLeft(ctx, NamespaceFor(spec.ProjectID), spec.ID); err != nil || left {
		return nil, cloud.ErrClusterLifecycle
	}
	a := &cloud.ClusterLifecycle{RowID: pgdoc.NewID(), ProjectID: spec.ProjectID, ServiceID: s.serviceID, ClusterID: spec.ID, ComputeID: compute, Target: *s.cfg.Lifecycle,
		ArgoNamespace: s.cfg.ArgoNamespace, Pool: pool, Bridge: bridge, CreateID: pgdoc.NewID()}
	now := time.Now().UTC()
	row := cloud.CloudResource{ID: a.RowID, ProjectID: a.ProjectID, ServiceID: a.ServiceID, ExternalID: a.ClusterID, Region: region, Type: cloud.TypeKubernetesCluster, CreatedAt: &now, UpdatedAt: &now,
		Data: map[string]any{"cluster": map[string]any{"id": spec.ID, "name": spec.DisplayName, "status": "CREATE_UNCONFIRMED", "network_id": bridge}}}
	if err := s.LifecycleStore.ReserveCluster(ctx, *a, row); err != nil {
		return nil, err
	}
	uid, err := createOwnedSecret(ctx, api, a, MarkerSecretName(spec.ID), "Opaque", nil)
	if err != nil {
		return a, err
	}
	a.MarkerUID = uid
	return a, nil
}

func createOwnedSecret(ctx context.Context, api managedCreator, a *cloud.ClusterLifecycle, name, kind string, data map[string]string) (string, error) {
	ns := NamespaceFor(a.ProjectID)
	obj := map[string]any{"apiVersion": "v1", "kind": "Secret", "type": kind, "metadata": map[string]any{"name": name, "namespace": ns,
		"labels":      map[string]any{LabelProject: a.ProjectID, LabelService: a.ServiceID, LabelManagedBy: ManagedByValue},
		"annotations": map[string]any{annotationComputeService: a.ComputeID, clusterCreateAnnotation: a.CreateID}}}
	if data != nil {
		obj["stringData"] = data
	}
	got, err := api.CreateManagedObject(ctx, obj)
	if err != nil || !ownedObject(got, a, ns, name) || digStr(got, "metadata", "annotations", annotationComputeService) != a.ComputeID {
		return "", cloud.ErrClusterLifecycle
	}
	return digStr(got, "metadata", "uid"), nil
}

func (s *Service) createRegistered(ctx context.Context, spec ClusterSpec, sec ClusterSecrets) (map[string]any, error) {
	api, ok := s.api.(managedCreator)
	a := sec.Registration
	if !ok || a == nil || s.cfg.Lifecycle == nil || a.Target != *s.cfg.Lifecycle || a.CreateID == "" || a.MarkerUID == "" || a.ApplicationUID != "" || a.ServiceID != s.serviceID || a.ClusterID != spec.ID || a.ProjectID != spec.ProjectID || a.ComputeID != sec.ComputeServiceID || a.Pool != spec.Infra.Pool || a.Bridge != spec.Infra.Bridge {
		return nil, cloud.ErrClusterLifecycle
	}
	if err := s.checkRegistrationTarget(ctx); err != nil {
		return nil, err
	}
	a.SecretUIDs = map[string]string{}
	for _, part := range []struct {
		name, kind string
		data       map[string]string
	}{
		{CloudSecretName(spec.ID), "Opaque", sec.Cloud},
		{CSIGatewaySecretName(spec.ID), "Opaque", sec.CSIGateway},
		{LBGatewaySecretName(spec.ID), "Opaque", sec.LBGateway},
		{CSISecretName(spec.ID), "addons.cluster.x-k8s.io/resource-set", map[string]string{"csi.yaml": sec.CSIManifest}},
	} {
		if part.name == CSISecretName(spec.ID) && sec.CSIManifest == "" || len(part.data) == 0 {
			continue
		}
		uid, err := createOwnedSecret(ctx, api, a, part.name, part.kind, part.data)
		if err != nil {
			return nil, err
		}
		a.SecretUIDs[part.name] = uid
	}
	if a.SecretUIDs[CloudSecretName(a.ClusterID)] == "" {
		return nil, cloud.ErrClusterLifecycle
	}
	app := BuildApplication(s.cfg, spec, s.serviceID, s.cfg.ChartVersion, BuildValues(s.cfg, spec))
	dig(app, "metadata", "annotations").(map[string]any)[clusterCreateAnnotation] = a.CreateID
	created, err := api.CreateManagedObject(ctx, app)
	if err != nil {
		return nil, cloud.ErrClusterLifecycle
	}
	a.ApplicationUID = digStr(created, "metadata", "uid")
	if !s.ownedApp(created, a) || s.checkRegistrationTarget(ctx) != nil {
		return nil, cloud.ErrClusterLifecycle
	}
	return clusterData(app, nil, nil), nil
}
