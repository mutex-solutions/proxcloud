package dbaas

import (
	"context"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

type releaseStore interface {
	RecordDatabaseRelease(context.Context, cloud.DatabaseRelease) error
	ArchiveDatabaseRelease(context.Context, cloud.DatabaseRelease, time.Time) error
}

type releaseInventory interface {
	GetCR(context.Context, string, string, string, string, string) (map[string]any, error)
	DatabaseObjectsLeft(context.Context, string, string) (bool, error)
}

func (s *Service) engineLeft(ctx context.Context, c cloud.DatabaseCleanup) (bool, error) {
	api, ok := s.api.(releaseInventory)
	if !ok {
		return false, errCleanupIdentity
	}
	var group, version, plural string
	name := c.ExternalID
	switch c.Engine {
	case EnginePostgreSQL, EngineFerretDB:
		group, version, plural = "postgresql.cnpg.io", "v1", "clusters"
		name = cnpgClusterName(c.Engine, name)
	case EngineMariaDB:
		group, version, plural = "k8s.mariadb.com", "v1alpha1", "mariadbs"
	case EngineMySQL:
		group, version, plural = "ps.percona.com", "v1", "perconaservermysqls"
	case EngineKafka:
		group, version, plural = "kafka.strimzi.io", "v1", "kafkas"
	case EngineOpenSearch:
		group, version, plural = "opensearch.org", "v1", "opensearchclusters"
	case EngineValkey:
		group, version, plural = "valkey.io", "v1alpha1", "valkeyclusters"
	default:
		return false, errCleanupIdentity
	}
	obj, err := api.GetCR(ctx, group, version, plural, c.Namespace, name)
	return obj != nil, err
}

// Never infer absence from an aggregate pending count or a previous inventory.
func (s *Service) releasedObjectsLeft(ctx context.Context, c cloud.DatabaseCleanup) (bool, error) {
	if app, err := s.api.GetApplication(ctx, c.ArgoNamespace, c.ExternalID); err != nil || app != nil {
		return true, err
	}
	if left, err := s.engineLeft(ctx, c); err != nil || left {
		return true, err
	}
	if left, err := s.loadBalancerServiceLeft(ctx, c.Namespace, c.ExternalID, c.Engine); err != nil || left {
		return true, err
	}
	return s.api.(releaseInventory).DatabaseObjectsLeft(ctx, c.Namespace, c.ExternalID)
}

func (s *Service) finishRegisteredDelete(ctx context.Context, row cloud.PendingDatabaseDelete) (bool, error) {
	c := row.Subject
	store, ok := s.cleanup.(releaseStore)
	if !ok || c.ServiceID != s.serviceID || c.ArgoNamespace != s.cfg.ArgoNamespace || c.Namespace != NamespaceFor(c.ProjectID) || !restoreDatabaseID.MatchString(c.ExternalID) || row.CreateOperation == "" || row.AcceptedAt == nil {
		return false, errCleanupIdentity
	}
	app, err := s.api.GetApplication(ctx, c.ArgoNamespace, c.ExternalID)
	if err != nil {
		return false, err
	}
	if app != nil {
		return false, s.driveAcceptance(ctx, row)
	}
	if err := s.endRebuild(ctx, c.ProjectID, c.ExternalID); err != nil {
		return false, err
	}
	name := MarkerSecretName(c.ExternalID)
	marker, err := s.api.GetCore(ctx, "secrets", c.Namespace, name)
	if err != nil {
		return false, err
	}
	if marker != nil {
		observed, err := s.markerCleanup(marker, c.Namespace, c.ProjectID, c.ExternalID)
		if err != nil || observed == nil || *observed != c || digStr(marker, "metadata", "annotations", createOperation) != row.CreateOperation {
			return false, errCleanupIdentity
		}
	}
	if row.Release == nil {
		// Without the original marker we cannot prove backup disposition or
		// permission to delete residual secrets. No synthetic release receipt.
		if marker == nil {
			return false, errCleanupIdentity
		}
		if left, err := s.engineLeft(ctx, c); err != nil || left {
			return false, err
		}
		if left, err := s.checkCleanup(ctx, c.Namespace, c.ProjectID, c.ExternalID, marker, &c); err != nil || left {
			return false, err
		}
		if c.Engine == EngineMariaDB {
			if gone, err := s.sweepMariaDBVolumes(ctx, c.Namespace, c.ExternalID, marker); err != nil || !gone {
				return false, err
			}
		}
		if left, err := s.releasedObjectsLeft(ctx, c); err != nil || left {
			return false, err
		}
		if err := s.removeRegisteredSecrets(ctx, c, marker); err != nil {
			return false, err
		}
		proof := cloud.DatabaseRelease{DatabaseCleanup: c, Target: s.target(), MarkerRevision: digStr(marker, "metadata", "resourceVersion"), VerifiedAt: time.Now().UTC()}
		// Re-read the committed proof on the next sweep before deleting the
		// last marker, including when this commit's outcome was uncertain.
		return false, store.RecordDatabaseRelease(ctx, proof)
	}
	proof := *row.Release
	if proof.DatabaseCleanup != c || proof.Target != s.target() || proof.VerifiedAt.Before(*row.AcceptedAt) || proof.MarkerRevision == "" || proof.MarkerGoneAt != nil {
		return false, errCleanupIdentity
	}
	if left, err := s.releasedObjectsLeft(ctx, c); err != nil || left {
		return false, err
	}
	if marker != nil {
		if dig(marker, "metadata", "deletionTimestamp") != nil {
			return false, nil
		}
		if digStr(marker, "metadata", "resourceVersion") != proof.MarkerRevision {
			return false, errCleanupIdentity
		}
		if err := s.api.DeleteCoreRevision(ctx, "secrets", c.Namespace, name, proof.MarkerRevision); err != nil {
			return false, err
		}
	}
	if now, err := s.api.GetCore(ctx, "secrets", c.Namespace, name); err != nil || now != nil {
		return false, err
	}
	if err := store.ArchiveDatabaseRelease(ctx, proof, time.Now().UTC()); err != nil {
		return false, err
	}
	return true, s.gcEmptyNamespace(ctx, c.Namespace, c.ProjectID)
}

func (s *Service) removeRegisteredSecrets(ctx context.Context, c cloud.DatabaseCleanup, marker map[string]any) error {
	sel := LabelProject + "=" + c.ProjectID + "," + LabelService + "=" + c.ServiceID + "," + LabelManagedBy + "=" + ManagedByValue
	secrets, err := s.api.ListSecrets(ctx, c.Namespace, sel)
	if err != nil {
		return err
	}
	for _, sec := range secrets {
		name := digStr(sec, "metadata", "name")
		if !strings.HasPrefix(name, c.ExternalID+"-") || name == MarkerSecretName(c.ExternalID) {
			continue
		}
		if !s.cleanupObject(sec, c.ProjectID, c.Namespace, name) {
			return errCleanupIdentity
		}
		if err := s.api.DeleteCoreRevision(ctx, "secrets", c.Namespace, name, digStr(sec, "metadata", "resourceVersion")); err != nil {
			return err
		}
		if obj, err := s.api.GetCore(ctx, "secrets", c.Namespace, name); err != nil {
			return err
		} else if obj != nil {
			return errCleanupIdentity
		}
	}
	if auth, err := s.api.GetCore(ctx, "secrets", c.Namespace, AuthSecretName(c.ExternalID)); err != nil {
		return err
	} else if auth != nil {
		return errCleanupIdentity
	}
	return s.expireDeletedBackups(ctx, c.ProjectID, c.ExternalID, marker)
}
