package cloud

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// sameInventoryRow compares the entire persisted row read for a visibility proof,
// not just a timestamp (some writers deliberately retain an older updatedAt).
func sameInventoryRow(a, b *CloudResource) bool {
	x, err := json.Marshal(a)
	if err != nil {
		return false
	}
	y, err := json.Marshal(b)
	return err == nil && bytes.Equal(x, y)
}

// UpdateIfUnchanged writes only the exact row whose inventory was validated.
// The comparison and mutation hold the same row lock in one transaction.
func (r *Repo) UpdateIfUnchanged(ctx context.Context, expected, fresh *CloudResource) (bool, error) {
	if err := r.ensure(ctx); err != nil {
		return false, err
	}
	changed := false
	err := r.db.WithTx(ctx, func(tc context.Context) error {
		var stored databaseRow
		found, err := r.resources.GetForUpdate(tc, expected.ID, &stored)
		if err != nil || !found {
			return err
		}
		cur := stored.CloudResource
		if !stored.accepts(fresh) || !sameInventoryRow(&cur, expected) || !volumeRefreshAllowed(&cur, fresh) {
			return nil
		}
		if err := r.settleAddons(tc, &cur, fresh.Data); err != nil {
			return err
		}
		record := toDbRecord(fresh)
		if cur.UID == "" && fresh.VerifiedVolume && eligibleVolume(&cur) {
			n, err := r.resources.Count(tc, matchByServiceExternal(&cur))
			if err != nil {
				return err
			}
			if n != 1 {
				return ErrVolumeIdentity
			}
			if err := r.issueVolumeUID(tc, cur.ID, fresh, record); err != nil {
				return err
			}
		}
		if cur.Type == TypeBucket && cur.CreatedAt == nil && fresh.CreatedAt != nil {
			record["createdAt"] = fresh.CreatedAt
		}
		changed, err = r.resources.SetByID(tc, cur.ID, record, nil)
		return err
	})
	return changed, err
}

// DeleteAndArchiveIfUnchanged retires the proved row atomically. A concurrent
// owner, CIDR, external-id or data change invalidates the proof, even if the
// writer reused updatedAt. History and deletion commit together, never separately.
func (r *Repo) DeleteAndArchiveIfUnchanged(ctx context.Context, expected *CloudResource, now time.Time) (bool, error) {
	if err := r.ensure(ctx); err != nil {
		return false, err
	}
	deleted := false
	err := r.db.WithTx(ctx, func(tc context.Context) error {
		var cur CloudResource
		found, err := r.resources.GetForUpdate(tc, expected.ID, &cur)
		if err != nil || !found {
			return err
		}
		if !sameInventoryRow(&cur, expected) || cur.UID != "" && cur.MovingSince != nil {
			return nil
		}
		if err := r.archive(tc, &cur, now, InventorySnapshotHash(&cur)); err != nil {
			return err
		}
		deleted, err = r.resources.DeleteByID(tc, cur.ID)
		return err
	})
	return deleted, err
}

// InsertIfAbsent cannot overwrite a row another writer added after validation.
// It takes the same external-id lock as Upsert, but has no update fallback.
func (r *Repo) InsertIfAbsent(ctx context.Context, res *CloudResource) (bool, error) {
	if err := r.ensure(ctx); err != nil {
		return false, err
	}
	inserted := false
	err := r.db.WithTx(ctx, func(tc context.Context) error {
		if err := r.lockClusterInsert(tc, res); err != nil {
			return err
		}
		if err := r.lockVolumeInventory(tc, res); err != nil {
			return err
		}
		if err := r.db.LockXact(tc, externalIDLock(res.ServiceID, res.ExternalID)); err != nil {
			return err
		}
		var cur CloudResource
		_, found, err := r.resources.FindOneForUpdate(tc, matchByServiceExternal(res), &cur)
		if err != nil || found {
			return err
		}
		if err := r.checkVolumeInsert(tc, res); err != nil {
			return err
		}
		if retired, err := r.retiredDatabase(tc, res); err != nil || retired {
			return err
		}
		// A server that gets a new row has its protection billed on the old one's line up to now.
		if err := r.settleAddons(tc, &CloudResource{Type: res.Type}, res.Data); err != nil {
			return err
		}
		doc := toDbRecord(res)
		if res.VerifiedVolume && eligibleVolume(res) {
			id := pgdoc.NewID()
			doc["_id"] = id
			if err := r.issueVolumeUID(tc, id, res, doc); err != nil {
				return err
			}
		}
		if res.CreatedAt != nil {
			doc["createdAt"] = res.CreatedAt
		}
		_, err = r.resources.InsertOne(tc, pgdoc.M(doc))
		inserted = err == nil
		return err
	})
	return inserted, err
}

// InventorySnapshotHash binds all persisted CloudResource fields, including Info
// and updatedAt. Callers use stored snapshots, never a fresh provider projection.
func InventorySnapshotHash(cr *CloudResource) string {
	b, err := json.Marshal(cr)
	if err != nil {
		return ""
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}
