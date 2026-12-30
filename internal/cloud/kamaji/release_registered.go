package kamaji

import (
	"context"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

func (s *Service) checkClusterSecrets(ctx context.Context, api releaseAPI, a cloud.ClusterLifecycle, requireAll bool) (map[string]map[string]any, error) {
	ns, id := NamespaceFor(a.ProjectID), a.ClusterID
	objects := map[string]map[string]any{}
	for _, name := range []string{MarkerSecretName(id), CloudSecretName(id), CSISecretName(id), CSIGatewaySecretName(id), LBGatewaySecretName(id)} {
		uid := a.SecretUIDs[name]
		if name == MarkerSecretName(id) {
			uid = a.MarkerUID
		}
		sec, err := api.GetCore(ctx, "secrets", ns, name)
		if err != nil {
			return nil, err
		}
		if sec == nil {
			if uid != "" && (requireAll || name == MarkerSecretName(id) && a.ReleasedAt == nil) {
				return nil, cloud.ErrClusterLifecycle
			}
			continue
		}
		if uid == "" || sec["kind"] != "Secret" || sec["apiVersion"] != "v1" || !ownedObject(sec, &a, ns, name) || digStr(sec, "metadata", "uid") != uid || digStr(sec, "metadata", "annotations", annotationComputeService) != a.ComputeID {
			return nil, cloud.ErrClusterLifecycle
		}
		objects[name] = sec
	}
	return objects, nil
}

func (s *Service) clusterGone(ctx context.Context, api releaseAPI, a cloud.ClusterLifecycle) (bool, error) {
	if err := s.checkRelease(ctx, a); err != nil {
		return false, err
	}
	if app, err := s.api.GetApplication(ctx, a.ArgoNamespace, a.ClusterID); err != nil || app != nil {
		return false, err
	}
	left, err := api.ClusterObjectsLeft(ctx, NamespaceFor(a.ProjectID), a.ClusterID)
	return !left && err == nil, err
}

// Each successful pass advances at most one irreversible boundary. A lost
// acknowledgement is retried from the original row, not inferred from a list.
func (s *Service) finishCluster(ctx context.Context, api releaseAPI, store releaseStore, a cloud.ClusterLifecycle) (bool, error) {
	ns, name := NamespaceFor(a.ProjectID), MarkerSecretName(a.ClusterID)
	objects, err := s.checkClusterSecrets(ctx, api, a, false)
	if err != nil {
		return false, err
	}
	if gone, err := s.clusterGone(ctx, api, a); err != nil || !gone {
		return false, err
	}
	if a.ReleasedAt == nil {
		if err := s.guardWorkers(ctx, a.ProjectID, a.ClusterID, a.ApplicationUID); err != nil {
			return false, err
		}
		if err := s.ReleaseRegistered(ctx, a); err != nil {
			return false, err
		}
		if gone, err := s.clusterGone(ctx, api, a); err != nil || !gone {
			return false, err
		}
		objects, err = s.checkClusterSecrets(ctx, api, a, false)
		if err != nil {
			return false, err
		}
		for _, key := range []string{CSISecretName(a.ClusterID), CSIGatewaySecretName(a.ClusterID), LBGatewaySecretName(a.ClusterID), CloudSecretName(a.ClusterID)} {
			if sec := objects[key]; sec != nil {
				if err := s.guardWorkers(ctx, a.ProjectID, a.ClusterID, a.ApplicationUID); err != nil {
					return false, err
				}
				if err := api.DeleteClusterSecret(ctx, ns, key, a.SecretUIDs[key], digStr(sec, "metadata", "resourceVersion")); err != nil {
					return false, err
				}
				if left, err := api.GetCore(ctx, "secrets", ns, key); err != nil || left != nil {
					return false, err
				}
			}
		}
		if err := s.checkRelease(ctx, a); err != nil {
			return false, err
		}
		return false, store.RecordClusterRelease(ctx, a, digStr(objects[name], "metadata", "resourceVersion"), time.Now().UTC())
	}
	if a.MarkerRevision == "" || a.ReleasedAt.Before(*a.AcceptedAt) || a.MarkerGoneAt != nil {
		return false, cloud.ErrClusterLifecycle
	}
	if s.ArchiveRegistered == nil || s.CheckRegistered == nil {
		return false, cloud.ErrClusterLifecycle
	}
	if err := s.CheckRegistered(ctx, a); err != nil {
		return false, err
	}
	marker := objects[name]
	delete(objects, name)
	if len(objects) != 0 {
		return false, cloud.ErrClusterLifecycle
	}
	if marker != nil {
		if dig(marker, "metadata", "deletionTimestamp") != nil {
			return false, nil
		}
		if digStr(marker, "metadata", "resourceVersion") != a.MarkerRevision {
			return false, cloud.ErrClusterLifecycle
		}
		if err := s.checkRelease(ctx, a); err != nil {
			return false, err
		}
		if err := api.DeleteClusterSecret(ctx, ns, name, a.MarkerUID, a.MarkerRevision); err != nil {
			return false, err
		}
	}
	if left, err := api.GetCore(ctx, "secrets", ns, name); err != nil || left != nil {
		return false, err
	}
	if err := s.checkRelease(ctx, a); err != nil {
		return false, err
	}
	if err := s.ArchiveRegistered(ctx, a, time.Now().UTC()); err != nil {
		return false, err
	}
	return true, nil
}
