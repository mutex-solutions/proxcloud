package cloud

import (
	"context"
	"errors"
	"fmt"
	"slices"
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
		cr.PendingMigration == "" && cr.MovingSince == nil && cr.RestoringSince == nil && cr.Data["volumeMovingSince"] == nil &&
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
	if cur.RestoringSince != nil {
		return false
	}
	a, b := volumeData(cur), volumeData(next)
	// On another node the same name can be another volume's data. Only PlaceVolumes, which goes by the slot, moves a row there.
	if node, _ := a["availability_zone"].(string); node != "" && node != b["availability_zone"] && fmt.Sprint(a["vmid"]) == fmt.Sprint(b["vmid"]) &&
		(a["pveUUID"] == nil || a["pveUUID"] == b["pveUUID"]) {
		return false
	}
	if cur.UID == "" && !next.VerifiedVolume {
		return true
	}
	if cur.UID != "" && (!eligibleVolume(cur) || !eligibleVolume(next) || next.ID != "" && next.ID != cur.ID) {
		return false
	}
	if a["vmid"] != nil && fmt.Sprint(a["vmid"]) != fmt.Sprint(b["vmid"]) {
		return false
	}
	if u, _ := a["pveUUID"].(string); u != "" && u != b["pveUUID"] {
		return false
	}
	old, _ := a["identity"].(string)
	fresh, _ := b["identity"].(string)
	return old == "" || old == fresh || strings.HasPrefix(old, "m-") && strings.HasPrefix(fresh, "c-")
}

// VolumeMove is part of the holder operation's durable pre-dispatch proof.
// RowID may change on recovery; UID and the first billing ID never do.
type VolumeMove struct {
	Service  string     `json:"service"`
	Project  string     `json:"project"`
	RowID    string     `json:"rowId"`
	UID      string     `json:"uid"`
	Source   string     `json:"source"`
	VMID     int        `json:"vmid"`
	UUID     string     `json:"uuid"`
	Stamp    *time.Time `json:"stamp,omitempty"`
	Revision string     `json:"revision,omitempty"`
	Delete   bool       `json:"delete,omitempty"`
}

func (m *VolumeMove) matches(row *CloudResource) bool {
	v := volumeData(row)
	return m.UID != "" && m.UID == row.UID && row.VolumeBillingID != "" && m.RowID == row.ID &&
		m.Project == row.ProjectID && m.Service == row.ServiceID && m.Source == row.ExternalID &&
		row.Type == TypeVolume && m.UUID != "" && m.UUID == v["pveUUID"] && fmt.Sprint(v["vmid"]) == fmt.Sprint(m.VMID) &&
		(m.Stamp == nil && row.MovingSince == nil || m.Stamp != nil && row.MovingSince != nil && m.Stamp.Equal(*row.MovingSince))
}

// BeginVolumeMove joins the holder lease+intent transaction. For a guarded
// keep the request already acquired its own mark; every other hop takes one here.
func (r *Repo) BeginVolumeMove(tc context.Context, m *VolumeMove) error {
	if err := r.db.LockXact(tc, volumeScope(m.Service, m.Project)); err != nil {
		return err
	}
	if err := r.db.LockXact(tc, externalIDLock(m.Service, m.Source)); err != nil {
		return err
	}
	var cur CloudResource
	found, err := r.resources.GetForUpdate(tc, m.RowID, &cur)
	if err != nil {
		return err
	}
	if !found || !m.matches(&cur) {
		return ErrVolumeIdentity
	}
	n, err := r.resources.Count(tc, matchByServiceExternal(&cur))
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrVolumeIdentity
	}
	if m.Stamp == nil {
		now := time.Now().UTC()
		m.Stamp, cur.MovingSince = &now, &now
		if _, err := r.resources.SetByID(tc, cur.ID, pgdoc.M{"movingSince": now}, nil); err != nil {
			return err
		}
	}
	m.Revision = InventorySnapshotHash(&cur)
	if m.Revision == "" {
		return ErrVolumeIdentity
	}
	return nil
}

// FinishVolumeMove publishes only a checked task result, in the same commit
// as settlement. On owner failover, replace the projection without creating a
// billable deletion. Keep lineage in the journal and never adopt an occupant.
func (r *Repo) FinishVolumeMove(tc context.Context, m *VolumeMove, fresh *CloudResource, replace bool, merge func(map[string]any, map[string]any)) error {
	if err := r.db.LockXact(tc, volumeScope(m.Service, m.Project)); err != nil {
		return err
	}
	ids := []string{m.Source}
	if fresh != nil {
		ids = append(ids, fresh.ExternalID)
	}
	slices.Sort(ids)
	for _, id := range ids {
		if err := r.db.LockXact(tc, externalIDLock(m.Service, id)); err != nil {
			return err
		}
	}
	var cur CloudResource
	found, err := r.resources.GetForUpdate(tc, m.RowID, &cur)
	if err != nil {
		return err
	}
	if !found || m.Stamp == nil || !m.matches(&cur) || m.Revision == "" || m.Revision != InventorySnapshotHash(&cur) {
		return ErrVolumeIdentity
	}
	if fresh == nil {
		if m.Delete {
			if err := r.archive(tc, &cur, time.Now().UTC(), m.Revision); err != nil {
				return err
			}
			_, err := r.resources.DeleteByID(tc, cur.ID)
			return err
		}
		_, err := r.resources.SetByID(tc, cur.ID, nil, []string{"movingSince"})
		return err
	}
	if !eligibleVolume(fresh) || fresh.UID != m.UID || fresh.ID != m.RowID || fresh.ProjectID != m.Project || fresh.ServiceID != m.Service || fresh.ExternalID == m.Source {
		return ErrVolumeIdentity
	}
	taken, err := r.resources.Exists(tc, matchByServiceExternal(fresh))
	if err != nil {
		return err
	}
	if taken {
		return ErrVolumeIdentity
	}
	now := time.Now().UTC()
	merge(cur.Data, fresh.Data)
	if fmt.Sprint(volumeData(fresh)["size"]) == "0" {
		volumeData(fresh)["size"] = volumeData(&cur)["size"]
	}
	cur.Data, cur.ExternalID, cur.UpdatedAt, cur.ExternalIDSince, cur.MovingSince = fresh.Data, fresh.ExternalID, &now, &now, nil
	if !replace {
		_, err := r.resources.SetByID(tc, cur.ID, pgdoc.M{"externalId": cur.ExternalID, "externalIdSince": now, "updatedAt": now, "data": cur.Data}, []string{"movingSince"})
		return err
	}
	if _, err := r.resources.DeleteByID(tc, cur.ID); err != nil {
		return err
	}
	cur.ID = pgdoc.NewID()
	_, err = r.resources.InsertOne(tc, &cur)
	return err
}

func volumeScope(service, project string) string {
	return "volume-inventory:" + service + ":" + project
}

func (r *Repo) lockVolumeInventory(tc context.Context, row *CloudResource) error {
	if row.Type != TypeVolume || volumeData(row)["pveUUID"] == nil {
		return nil
	}
	return r.db.LockXact(tc, volumeScope(row.ServiceID, row.ProjectID))
}

// The destination volid isn't known before dispatch. An inline list is not
// allowed to create a second charge while the journal is waiting for proof.
func (r *Repo) checkVolumeInsert(tc context.Context, row *CloudResource) error {
	if row.Type != TypeVolume || volumeData(row)["pveUUID"] == nil {
		return nil
	}
	filter := pgdoc.M{"serviceId": row.ServiceID, "projectId": row.ProjectID, "type": TypeVolume, "uid": pgdoc.M{"$ne": nil}, "movingSince": pgdoc.M{"$ne": nil}}
	held, err := r.resources.Exists(tc, filter)
	if err != nil {
		return err
	}
	if held {
		return ErrVolumeIdentity
	}
	if row.Info != nil && row.Info.UpdatedAt != nil {
		retired, err := r.history.Exists(tc, pgdoc.M{"serviceId": row.ServiceID, "type": TypeVolume, "externalId": row.ExternalID,
			"uid": pgdoc.M{"$ne": nil}, "deletedAt": pgdoc.M{"$gte": *row.Info.UpdatedAt}})
		if err != nil {
			return err
		}
		if retired {
			return ErrVolumeIdentity
		}
		delete(filter, "movingSince")
		filter["externalIdSince"] = pgdoc.M{"$gte": *row.Info.UpdatedAt}
		stale, err := r.resources.Exists(tc, filter)
		if err != nil {
			return err
		}
		if stale {
			return ErrVolumeIdentity
		}
	}
	return nil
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
			if cur.VolumeBillingID == "" {
				return ErrVolumeIdentity
			}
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
