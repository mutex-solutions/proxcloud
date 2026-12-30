package cloud

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/paging"
)

var ErrVolumeIdentity = errors.New("cloud: volume identity is unresolved")

// EnsureVolumeIdentities is additive. No legacy history is stitched together.
// Issuance receipts are never deleted, including when the last row is retired.
func (r *Repo) EnsureVolumeIdentities(ctx context.Context) error {
	if err := r.ensure(ctx); err != nil {
		return err
	}
	if err := r.db.C("volumeIdentity").Ensure(ctx); err != nil {
		return err
	}
	return r.db.WithTx(ctx, func(tc context.Context) error {
		if err := r.db.LockXact(tc, "volumeIdentity:schema"); err != nil {
			return err
		}
		tx, err := r.db.Tx(tc)
		if err != nil {
			return err
		}
		_, err = tx.Exec(tc, `CREATE UNIQUE INDEX IF NOT EXISTS cloud_volume_uid ON "cloudResource" ((doc->>'uid')) WHERE doc->>'type'='VOLUME' AND doc->>'uid' IS NOT NULL;
			CREATE UNIQUE INDEX IF NOT EXISTS cloud_volume_birth ON "volumeIdentity" ((doc->>'billingId'))`)
		return err
	})
}

func volumeData(cr *CloudResource) map[string]any {
	v, _ := cr.Data["volume"].(map[string]any)
	return v
}

func eligibleVolume(cr *CloudResource) bool {
	v := volumeData(cr)
	u, _ := v["pveUUID"].(string)
	return cr.Type == TypeVolume && cr.ServiceID != "" && cr.ProjectID != "" && cr.ExternalID != "" &&
		cr.PendingMigration == "" && cr.MovingSince == nil && cr.Data["volumeMovingSince"] == nil &&
		v["volumeMovingSince"] == nil && v["holderCarrier"] == nil && v["k8sCluster"] == nil &&
		!strings.Contains(cr.ExternalID, "-pvc-") && u != "" && v["vmid"] != nil
}

// An inline read must not overwrite the generation markers that the verified
// inventory needs to retire a reused VMID/volid. Only a proved move changes VM.
func volumeRefreshAllowed(cur, next *CloudResource) bool {
	if cur.Type != TypeVolume && next.Type != TypeVolume {
		return true
	}
	if cur.Type != next.Type || cur.ProjectID != next.ProjectID || cur.ServiceID != next.ServiceID || cur.ExternalID != next.ExternalID {
		return false
	}
	a, b := volumeData(cur), volumeData(next)
	if cur.UID != "" && (!eligibleVolume(cur) || !eligibleVolume(next) || next.ID != "" && next.ID != cur.ID ||
		fmt.Sprint(a["vmid"]) != fmt.Sprint(b["vmid"])) {
		return false
	}
	if u, _ := a["pveUUID"].(string); u != "" && u != b["pveUUID"] {
		return false
	}
	old, _ := a["identity"].(string)
	fresh, _ := b["identity"].(string)
	return old == "" || old == fresh || strings.HasPrefix(old, "m-") && strings.HasPrefix(fresh, "c-")
}

// issueVolumeUID runs under the row or insertion lock. The UUID primary key
// remains reserved forever; a collision fails the transaction, not an upsert.
func (r *Repo) issueVolumeUID(ctx context.Context, id string, fresh *CloudResource, patch pgdoc.M) error {
	if !fresh.VerifiedVolume || !eligibleVolume(fresh) || id == "" {
		return nil
	}
	uid := uuid.NewString()
	_, err := r.db.C("volumeIdentity").InsertOne(ctx, pgdoc.M{"_id": uid, "billingId": id,
		"projectId": fresh.ProjectID, "serviceId": fresh.ServiceID, "issuedAt": time.Now().UTC()})
	if err != nil {
		return err
	}
	patch["uid"], patch["volumeBillingId"] = uid, id
	return nil
}

// TouchVolumeUID is for a specific row that the caller just verified against
// current inventory. Compare the whole snapshot, tolerating only a concurrent
// first touch. Never change the label, revision, start date or charge clock.
func (r *Repo) TouchVolumeUID(ctx context.Context, expected, fresh *CloudResource) (*CloudResource, error) {
	if !fresh.VerifiedVolume || !eligibleVolume(expected) || !eligibleVolume(fresh) || !volumeRefreshAllowed(expected, fresh) {
		return nil, ErrVolumeIdentity
	}
	var cur CloudResource
	err := r.db.WithTx(ctx, func(tc context.Context) error {
		if err := r.db.LockXact(tc, externalIDLock(expected.ServiceID, expected.ExternalID)); err != nil {
			return err
		}
		found, err := r.resources.GetForUpdate(tc, expected.ID, &cur)
		if err != nil {
			return err
		}
		before := cur
		if expected.UID == "" {
			before.UID, before.VolumeBillingID = "", ""
		}
		if !found || !sameInventoryRow(&before, expected) {
			return ErrVolumeIdentity
		}
		n, err := r.resources.Count(tc, matchByServiceExternal(&cur))
		if err != nil {
			return err
		}
		if n != 1 {
			return ErrVolumeIdentity
		}
		if cur.UID != "" {
			return nil
		}
		patch := pgdoc.M{}
		if err := r.issueVolumeUID(tc, cur.ID, fresh, patch); err != nil {
			return err
		}
		ok, err := r.resources.SetByID(tc, cur.ID, patch, nil)
		if err != nil {
			return err
		}
		if !ok {
			return ErrRowGone
		}
		cur.UID, cur.VolumeBillingID = patch["uid"].(string), cur.ID
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &cur, nil
}

// ListVolumeUID deliberately has no 'elsewhere' fallback. The unique live
// binding is filtered on all four coordinates before applying a cursor.
func (r *Repo) ListVolumeUID(ctx context.Context, project, service, uid string, p paging.Params) ([]CloudResource, *string, *string, error) {
	filter := pgdoc.M{"projectId": project, "serviceId": service, "type": TypeVolume, "uid": uid}
	var rows []CloudResource
	var next, prev *string
	var err error
	if p.Active {
		rows, next, prev, err = paging.Keyset(ctx, r.resources, filter, p, func(c CloudResource) string { return c.ID })
	} else {
		rows, err = r.findAll(ctx, filter)
	}
	if err != nil {
		return nil, nil, nil, err
	}
	if len(rows) > 1 || len(rows) == 1 && (!eligibleVolume(&rows[0]) || rows[0].VolumeBillingID == "") {
		return nil, nil, nil, ErrVolumeIdentity
	}
	return rows, next, prev, nil
}
