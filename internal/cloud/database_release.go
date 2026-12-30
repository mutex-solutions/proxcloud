package cloud

import (
	"context"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// DatabaseRelease is scoped to Kubernetes objects, not to erasure of physical
// storage or provider address pools. MarkerGoneAt is written at archive only.
type DatabaseRelease struct {
	DatabaseCleanup
	Target         DatabaseTarget `json:"target"`
	MarkerRevision string         `json:"markerRevision"`
	VerifiedAt     time.Time      `json:"verifiedAt"`
	MarkerGoneAt   *time.Time     `json:"markerGoneAt,omitempty"`
}

func (row databaseRow) canRelease(proof DatabaseRelease) bool {
	c := proof.DatabaseCleanup
	return row.deleting(c) && row.Registration.Target == proof.Target && row.DatabaseMeter.AcceptedAt != nil &&
		row.Check != nil && row.Check.DatabaseCleanup == c && row.Check.MarkerRevision == proof.MarkerRevision && !row.Check.ObservedAt.IsZero() &&
		!proof.VerifiedAt.Before(row.Check.ObservedAt) && !proof.VerifiedAt.Before(*row.DatabaseMeter.AcceptedAt) &&
		proof.MarkerRevision != "" && proof.MarkerGoneAt == nil
}

// RecordDatabaseRelease is the commit barrier before conditional marker
// deletion. An uncertain commit must be reread on the next sweep.
func (r *Repo) RecordDatabaseRelease(ctx context.Context, proof DatabaseRelease) error {
	if err := pgdoc.RejectInheritedTransaction(ctx); err != nil {
		return err
	}
	return r.db.WithTx(ctx, func(tc context.Context) error {
		var row databaseRow
		ok, err := r.resources.GetForUpdate(tc, proof.RowID, &row)
		if err != nil {
			return err
		}
		if !ok || !row.canRelease(proof) {
			return errDatabaseCheck
		}
		if row.Release != nil {
			if !row.canRelease(*row.Release) || row.Release.MarkerRevision != proof.MarkerRevision {
				return errDatabaseCheck
			}
			return nil
		}
		ok, err = r.resources.SetByID(tc, proof.RowID, pgdoc.M{"databaseRelease": proof, "data.releaseVerifiedAt": proof.VerifiedAt.UTC().Format(time.RFC3339Nano)}, nil)
		if err == nil && !ok {
			return errDatabaseCheck
		}
		return err
	})
}

// ArchiveDatabaseRelease consumes a previously committed receipt only after
// an independent absent marker read. A stale worker cannot archive a new row.
func (r *Repo) ArchiveDatabaseRelease(ctx context.Context, proof DatabaseRelease, goneAt time.Time) error {
	if err := pgdoc.RejectInheritedTransaction(ctx); err != nil {
		return err
	}
	if goneAt.Before(proof.VerifiedAt) {
		return errDatabaseCheck
	}
	return r.db.WithTx(ctx, func(tc context.Context) error {
		if err := r.db.LockXact(tc, externalIDLock(proof.ServiceID, proof.ExternalID)); err != nil {
			return err
		}
		var row databaseRow
		ok, err := r.resources.GetForUpdate(tc, proof.RowID, &row)
		if err != nil {
			return err
		}
		if !ok || !row.canRelease(proof) || row.Release == nil || *row.Release != proof {
			return errDatabaseCheck
		}
		exists, err := r.history.Exists(tc, pgdoc.M{"cloudResourceId": proof.RowID})
		if err != nil {
			return err
		}
		if exists {
			return errDatabaseCheck
		}
		goneAt = goneAt.UTC()
		proof.MarkerGoneAt = &goneAt
		archive := databaseArchive{History: historyOf(&row.CloudResource, goneAt), Registration: row.Registration, Binding: row.Binding, Check: row.Check, Release: &proof}
		if _, err := r.history.InsertOne(tc, archive); err != nil {
			return err
		}
		ok, err = r.resources.DeleteByID(tc, proof.RowID)
		if err == nil && !ok {
			return errDatabaseCheck
		}
		return err
	})
}

// Registered databases are created by reservation only. A stale list or
// replacement under a retired ID cannot recreate an unregistered row.
func (r *Repo) retiredDatabase(ctx context.Context, res *CloudResource) (bool, error) {
	if res.Type == TypeKubernetesCluster {
		return r.history.Exists(ctx, pgdoc.M{"externalId": res.ExternalID, "clusterLifecycle": pgdoc.M{"$exists": true}})
	}
	if res.Type != TypeDatabaseCluster {
		return false, nil
	}
	return r.history.Exists(ctx, pgdoc.M{"serviceId": res.ServiceID, "externalId": res.ExternalID, "databaseRegistration": pgdoc.M{"$exists": true}})
}
