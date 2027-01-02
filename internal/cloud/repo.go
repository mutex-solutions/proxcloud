package cloud

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/access"
	"github.com/mutex-solutions/proxcloud/internal/platform/paging"
)

// Repo is the `cloudResource` persistence + sync layer (+ the `cloudResourceHistory`
// archive). The count reads back the project endpoints; the transactional locked
// upsert/OCC-update + archive + recreation guard back the sync job.
type Repo struct {
	db        *pgdoc.DB
	resources *pgdoc.Store
	history   *pgdoc.Store
	meter     *pgdoc.Store
	tasks     *pgdoc.Store
	access    *access.Store
	ensured   atomic.Bool // resources, history and grants exist
}

// Indexes serve the reads of the archive: the charge of a project and provider, one row by the id it had, and the runner
// minutes of a billing profile. Nothing deletes archived rows, so pgdoc.BuildIndexes builds them beside the running portal.
var Indexes = []pgdoc.Index{
	{Table: "cloudResourceHistory", Name: "projectId_serviceId", Fields: []pgdoc.IndexField{pgdoc.F("projectId"), pgdoc.F("serviceId")}},
	{Table: "cloudResourceHistory", Name: "cloudResourceId", Fields: []pgdoc.IndexField{pgdoc.F("cloudResourceId")}},
	{Table: "cloudResourceHistory", Name: "billingProfileId", Fields: []pgdoc.IndexField{pgdoc.F("data.billingProfileId"), pgdoc.F("serviceId"), pgdoc.F("type")}},
}

func NewRepo(db *pgdoc.DB) *Repo {
	return &Repo{
		db:        db,
		resources: db.C("cloudResource"),
		history:   db.C("cloudResourceHistory"),
		meter:     db.C("meterState"),
		tasks:     db.C("vmTaskEvent"),
		access:    access.NewStore(db),
	}
}

// DB is the database the rows live in (advisory locks around a count and the write it gates).
func (r *Repo) DB() *pgdoc.DB { return r.db }

// ensure creates the backing tables on first use. Insert/Update open a
// transaction as their first statement, where the store's on-demand
// table-create can't fire (a failed statement aborts the tx), so the tables
// must exist beforehand. Until that has worked once in this process, every
// write tries it: one that failed (the database away for a moment, a caller
// whose context ended) must not fail every later write of the process.
func (r *Repo) ensure(ctx context.Context) error {
	if r.ensured.Load() {
		return nil
	}
	if err := r.resources.Ensure(ctx); err != nil {
		return err
	}
	if err := r.history.Ensure(ctx); err != nil {
		return err
	}
	if err := r.access.Grants.Ensure(ctx); err != nil {
		return err
	}
	if pgdoc.RejectInheritedTransaction(ctx) == nil { // a caller's rollback takes the tables away again
		r.ensured.Store(true)
	}
	return nil
}

// EnsureIndexes creates the indexes of the reads by project (lists, counts, quotas, the charge), by the provider's own id
// (each sync, for every resource) and by user (key pairs). 12,000 rows take a fifth of a second each, in which writes wait.
func (r *Repo) EnsureIndexes(ctx context.Context) error {
	if err := r.ensure(ctx); err != nil {
		return err
	}
	if err := r.resources.EnsureIndex(ctx, "projectId", false, pgdoc.F("projectId")); err != nil {
		return err
	}
	if err := r.resources.EnsureIndex(ctx, "serviceId_externalId", false, pgdoc.F("serviceId"), pgdoc.F("externalId")); err != nil {
		return err
	}
	return r.resources.EnsureIndex(ctx, "userId", false, pgdoc.F("userId"))
}

// Ensure is ensure for a caller that reads the rows in a transaction of its own: there a missing table is an error, not an empty one.
func (r *Repo) Ensure(ctx context.Context) error { return r.ensure(ctx) }

// toDbRecord is the set-patch used by both Insert and Update. Never write
// pricePlan, availabilityZone, _id or a refresh's createdAt onto an existing row.
func toDbRecord(r *CloudResource) pgdoc.M {
	return r.recordFor(r)
}

// Keep the locked row's clock, including the copy the console reads in Info.
// Rescue a legacy info-only timestamp before a refresh can clear it.
func (cur *CloudResource) recordFor(r *CloudResource) pgdoc.M {
	created := cur.CreationTime()
	info := r.Info
	if created != nil && info != nil && info.CreatedAt != nil {
		info = &Info{CreatedAt: created, UpdatedAt: info.UpdatedAt}
	}
	doc := pgdoc.M{
		"serviceId":  r.ServiceID,
		"externalId": r.ExternalID,
		"type":       r.Type,
		"region":     r.Region,
		"projectId":  r.ProjectID,
		"userId":     r.UserID,
		"updatedAt":  r.UpdatedAt,
		"info":       info,
		"data":       r.Data,
	}
	if cur.CreatedAt == nil && created != nil {
		doc["createdAt"] = created
	}
	return doc
}

// StampCreatedAtIfNull dates a newly published server or image, or repairs a
// legacy row. Replace the request time in info, if present, in the same write.
func (r *Repo) StampCreatedAtIfNull(ctx context.Context, serviceID, externalID string, t time.Time) error {
	_, err := r.resources.SetFieldsOne(ctx,
		pgdoc.M{"serviceId": serviceID, "externalId": externalID, "createdAt": nil},
		pgdoc.M{"createdAt": t, "info.createdAt": t}, nil)
	return err
}

// matchByServiceExternal is the (externalId == , serviceId ∈ [serviceId]) filter. The
// single-element $in matches serviceId against a one-element set.
func matchByServiceExternal(r *CloudResource) pgdoc.M {
	return pgdoc.M{
		"externalId": r.ExternalID,
		"serviceId":  pgdoc.M{"$in": []string{r.ServiceID}},
	}
}

// Insert is the upsert path: a row-locked find on {externalId, serviceId∈[id]} then
// update-or-insert, in one transaction. Creates or replaces the matching doc and returns
// the post-image. createdAt is written only on the insert leg (immutable thereafter).
func (r *Repo) Insert(ctx context.Context, res *CloudResource) (*CloudResource, error) {
	return r.Upsert(ctx, res, nil)
}

// Upsert is Insert for a caller that read no row for res: should one be there by now (a retype just moved its row
// onto this id), merge(stored, res) first carries over what res does not know (CacheMerger).
func (r *Repo) Upsert(ctx context.Context, res *CloudResource, merge func(cached, fresh map[string]any)) (*CloudResource, error) {
	return r.upsert(ctx, res, merge, false, nil)
}

// UpsertOwn is Upsert for a writer that may only write rows of res.ProjectID (an inline write of a Proxmox project's
// disks: a volid names a VM number, and a freed number goes to the next VM of any project). The project is compared
// here, on the row found for update under the id lock: a compare on an earlier read let a row committed in between,
// or one the read failed to return, be written after all. A row of another project gives ExternalIDHeldError before
// the merge and before any write, so nothing of that row reaches res either. A row of the project keeps everything
// but its data and updatedAt. A user-scoped SSH key must instead belong to the same user and no project.
func (r *Repo) UpsertOwn(ctx context.Context, res *CloudResource, merge func(cached, fresh map[string]any)) (*CloudResource, error) {
	return r.upsert(ctx, res, merge, true, nil)
}

// UpsertGeneration is UpsertOwn with a generation check under the external-id
// and row locks. Only proof that the old resource is gone permits replacing it.
func (r *Repo) UpsertGeneration(ctx context.Context, res *CloudResource, replaces func(old, next *CloudResource) (bool, error)) (*CloudResource, error) {
	return r.upsert(ctx, res, nil, true, replaces)
}

func (r *Repo) upsert(ctx context.Context, res *CloudResource, merge func(cached, fresh map[string]any), own bool, replaces func(old, next *CloudResource) (bool, error)) (*CloudResource, error) {
	if err := r.ensure(ctx); err != nil {
		return nil, err
	}
	var out CloudResource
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
		var stored databaseRow
		id, found, err := r.resources.FindOneForUpdate(tc, matchByServiceExternal(res), &stored)
		if err != nil {
			return err
		}
		if found && !stored.accepts(res) {
			return ErrDatabaseRegistration
		}
		cur := stored.CloudResource
		if found && replaces != nil {
			stale, err := replaces(&cur, res)
			if err != nil {
				return err
			}
			if stale {
				if err := r.DeleteAndArchive(tc, &cur, time.Now().UTC()); err != nil {
					return err
				}
				found = false
			}
		}
		// A late refresh must not bring a deleted row and its bill back or overwrite a replacement with the same name.
		if merge != nil && (res.Type == TypeServer || res.Type == TypeBucket) && res.ID != "" && (!found || id != res.ID) {
			return ErrRowGone
		}
		record, original := res, res
		if found {
			original = &cur
			if own && res.Type == TypeKeypair && (cur.Type != TypeKeypair || cur.ProjectID != "" || res.UserID == "" || cur.UserID != res.UserID) {
				return &ExternalIDHeldError{ExternalID: res.ExternalID, ProjectID: cur.ProjectID, RowID: id}
			}
			if own && res.ProjectID != "" && cur.ProjectID != res.ProjectID {
				return &ExternalIDHeldError{ExternalID: res.ExternalID, ProjectID: cur.ProjectID, RowID: id}
			}
			if !volumeRefreshAllowed(&cur, res) {
				return ErrRowGone
			}
			if merge != nil && res.Data != nil {
				merge(cur.Data, res.Data)
			}
			if err := r.settleAddons(tc, &cur, res.Data); err != nil {
				return err
			}
			if own {
				cur.Data, cur.UpdatedAt = res.Data, res.UpdatedAt
				record = &cur
			}
		}
		doc := original.recordFor(record)
		// A disk import already answered with a BUILD row. Promote only that
		// project's pending row, under the same generation and external-ID locks.
		if replaces != nil && res.ID != "" && !found {
			var pending CloudResource
			ok, err := r.resources.GetForUpdate(tc, res.ID, &pending)
			if err != nil {
				return err
			}
			if ok {
				if !pending.PendingCreate() || pending.ServiceID != res.ServiceID || pending.ProjectID != res.ProjectID || pending.Type != res.Type {
					return ErrRowGone
				}
				id, found = res.ID, true
				if pending.CreatedAt == nil {
					doc["createdAt"] = res.CreatedAt
				} else {
					doc = pending.recordFor(res)
				}
				doc["externalIdSince"] = time.Now().UTC()
			}
		}
		if replaces != nil {
			doc["pendingMigration"] = res.PendingMigration
		}
		if found {
			if _, err := r.resources.SetByID(tc, id, doc, nil); err != nil {
				return err
			}
		} else {
			if err := r.checkVolumeInsert(tc, res); err != nil {
				return err
			}
			if retired, err := r.retiredDatabase(tc, res); err != nil {
				return err
			} else if retired {
				return ErrDatabaseRegistration
			}
			if res.CreatedAt != nil {
				doc["createdAt"] = res.CreatedAt
			}
			if id, err = r.resources.InsertOne(tc, doc); err != nil {
				return err
			}
		}
		_, err = r.resources.Get(tc, id, &out)
		return err
	})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// Update is the optimistic-concurrency path: the same filter, row-locked, PLUS the
// stored-updatedAt ≤ incoming-updatedAt guard (compared in Go), NO insert. Returns
// (nil,nil) when no doc matches or a newer doc already exists (the OCC guard rejected the
// write) so the caller can fall back to re-reading the latest.
func (r *Repo) Update(ctx context.Context, res *CloudResource) (*CloudResource, error) {
	return r.update(ctx, res, false)
}

// UpdateOwn is Update for a writer that may only write rows of res.ProjectID (a project's sync). The project is
// compared on the row found for update, as UpsertOwn does: a row of another project gives ExternalIDHeldError and is
// not written.
func (r *Repo) UpdateOwn(ctx context.Context, res *CloudResource) (*CloudResource, error) {
	return r.update(ctx, res, true)
}

func (r *Repo) update(ctx context.Context, res *CloudResource, own bool) (*CloudResource, error) {
	if err := r.ensure(ctx); err != nil {
		return nil, err
	}
	var out *CloudResource
	err := r.db.WithTx(ctx, func(tc context.Context) error {
		var stored databaseRow
		id, found, err := r.resources.FindOneForUpdate(tc, matchByServiceExternal(res), &stored)
		if err != nil || !found {
			return err
		}
		if !stored.accepts(res) {
			return nil
		}
		cur := stored.CloudResource
		if own && res.ProjectID != "" && cur.ProjectID != res.ProjectID {
			return &ExternalIDHeldError{ExternalID: res.ExternalID, ProjectID: cur.ProjectID, RowID: id}
		}
		if !volumeRefreshAllowed(&cur, res) {
			return ErrRowGone
		}
		// OCC guard: proceed only when stored updatedAt ≤ incoming. An incoming write without a
		// timestamp is rejected. A stored row without one is older than any read: rejecting it
		// would leave the row out of every sync, for good.
		if res.UpdatedAt == nil || (cur.UpdatedAt != nil && cur.UpdatedAt.After(*res.UpdatedAt)) {
			return nil // OCC reject (DB newer) — caller re-reads latest
		}
		if err := r.settleAddons(tc, &cur, res.Data); err != nil {
			return err
		}
		if _, err := r.resources.SetByID(tc, id, cur.recordFor(res), nil); err != nil {
			return err
		}
		var post CloudResource
		if _, err := r.resources.Get(tc, id, &post); err != nil {
			return err
		}
		out = &post
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ErrRowGone: ChangeExternalID found no row to keep (a sync archived it first).
var ErrRowGone = errors.New("cloud: the resource's row is gone")

// externalIDLock serialises the writers of one (service, external id): an upsert and a rename to that id.
func externalIDLock(serviceID, externalID string) string {
	return "cloudResource:" + serviceID + ":" + externalID
}

// ExternalIDHeldError: ChangeExternalID, UpsertOwn or UpdateOwn found the id on a row of another project and changed nothing.
// Its text names neither that project nor its row: the fields are for the operator's log, not for an answer.
type ExternalIDHeldError struct{ ExternalID, ProjectID, RowID string }

func (e *ExternalIDHeldError) Error() string {
	return "cloud: a row of another project holds external id " + e.ExternalID
}

// ChangeExternalID follows a resource whose provider id changed, keeping the row and so its id. A row
// a sync already made for the new id goes: it is the same resource seen too early. When the row itself
// is gone (ErrRowGone) nothing changes, so the sync's row stays the one resource left. A row of another
// project under the new id is not this resource (on Proxmox a volid names a VM number, and a freed number
// goes to the next VM of any project: it is the stale row of a destroyed disk). It stays, and so does res
// (ExternalIDHeldError): two rows under one id would make every read by id take either.
func (r *Repo) ChangeExternalID(ctx context.Context, res *CloudResource, externalID string) error {
	return r.db.WithTx(ctx, func(tc context.Context) error {
		// Without the lock an upsert of externalID running now does not see this row under it yet, and adds a second.
		if err := r.db.LockXact(tc, externalIDLock(res.ServiceID, externalID)); err != nil {
			return err
		}
		var cur databaseRow
		if found, err := r.resources.GetForUpdate(tc, res.ID, &cur); err != nil {
			return err
		} else if !found {
			return ErrRowGone
		}
		if res.Type == TypeImage && res.PendingCreate() && (cur.Type != res.Type || cur.ProjectID != res.ProjectID || cur.ServiceID != res.ServiceID || cur.ExternalID != res.ExternalID) {
			return ErrRowGone
		}
		if cur.UID != "" {
			return ErrVolumeIdentity
		}
		if cur.Registration != nil || cur.Cluster != nil {
			return ErrDatabaseRegistration
		}
		under := pgdoc.M{"externalId": externalID, "serviceId": res.ServiceID, "_id": pgdoc.M{"$ne": res.ID}}
		var held []databaseRow
		if err := r.resources.Find(tc, under, &held); err != nil {
			return err
		}
		for i := range held {
			if held[i].UID != "" {
				return ErrVolumeIdentity
			}
			if held[i].Registration != nil || held[i].Cluster != nil {
				return ErrDatabaseRegistration
			}
			if cur.Type == TypeImage && cur.PendingCreate() {
				// The sampler may have seen the publication before its job. Only
				// collapse a row of that exact template, not a reused VMID.
				id, _ := res.Data["pveUUID"].(string)
				if held[i].Type != TypeImage || id == "" || held[i].Data["pveUUID"] != id {
					return ErrRowGone
				}
			}
			if held[i].ProjectID != cur.ProjectID {
				return &ExternalIDHeldError{ExternalID: externalID, ProjectID: held[i].ProjectID, RowID: held[i].ID}
			}
		}
		if _, err := r.resources.DeleteMany(tc, under); err != nil {
			return err
		}
		now := time.Now().UTC()
		if _, err := r.resources.SetByID(tc, res.ID, pgdoc.M{"externalId": externalID, "externalIdSince": now}, []string{"movingSince"}); err != nil {
			return err
		}
		res.ExternalID, res.ExternalIDSince, res.MovingSince = externalID, &now, nil
		return nil
	})
}

// MarkMoving sets (t) or clears (nil) CloudResource.MovingSince.
func (r *Repo) MarkMoving(ctx context.Context, res *CloudResource, t *time.Time) error {
	if res.Type == TypeVolume {
		if res.UID != "" {
			return ErrVolumeIdentity
		}
		ok, err := r.MarkMovingIfUnchanged(ctx, res, t)
		if err != nil {
			return err
		}
		if !ok {
			return ErrVolumeIdentity
		}
		return nil
	}
	var err error
	if t == nil {
		_, err = r.resources.SetByID(ctx, res.ID, nil, []string{"movingSince"})
	} else {
		_, err = r.resources.SetByID(ctx, res.ID, pgdoc.M{"movingSince": *t}, nil)
	}
	if err == nil {
		res.MovingSince = t
	}
	return err
}

// MarkMovingIfUnchanged is MarkMoving on the condition that the row still has the mark res has, none included: one
// statement, which reports whether it wrote. An error leaves open whether it did.
func (r *Repo) MarkMovingIfUnchanged(ctx context.Context, res *CloudResource, t *time.Time) (bool, error) {
	filter := pgdoc.M{"_id": res.ID, "movingSince": nil}
	if res.Type == TypeVolume {
		if res.UID != "" {
			return false, ErrVolumeIdentity
		}
		filter["uid"], filter["externalId"], filter["serviceId"], filter["projectId"] = nil, res.ExternalID, res.ServiceID, res.ProjectID
	}
	if res.MovingSince != nil {
		// The stored text, not the instant: a timestamptz would round the nanoseconds a mark is written with.
		filter["movingSince"] = res.MovingSince.Format(time.RFC3339Nano)
	}
	set, unset := pgdoc.M{"movingSince": t}, []string(nil)
	if t == nil {
		set, unset = nil, []string{"movingSince"}
	}
	ok, err := r.resources.SetFieldsOne(ctx, filter, set, unset)
	if ok {
		res.MovingSince = t
	}
	return ok, err
}

func guardedVolumeFilter(res *CloudResource) pgdoc.M {
	v, _ := res.Data["volume"].(map[string]any)
	var uid any
	if res.UID != "" {
		uid = res.UID
	}
	return pgdoc.M{"_id": res.ID, "type": TypeVolume, "serviceId": res.ServiceID, "projectId": res.ProjectID,
		"externalId": res.ExternalID, "data.volume.vmid": v["vmid"], "data.volume.pveUUID": v["pveUUID"], "movingSince": nil, "uid": uid}
}

// MarkGuardedVolume only acquires an unmarked row or releases this exact
// acquisition on the same carrier. Unlike MarkMovingIfUnchanged it never
// takes over an older mark and binds the project, service and old volume ID.
func (r *Repo) MarkGuardedVolume(ctx context.Context, res *CloudResource, stamp *time.Time) (bool, error) {
	filter := guardedVolumeFilter(res)
	if res.Type != TypeVolume || res.ID == "" || res.ExternalID == "" || res.ServiceID == "" || res.ProjectID == "" ||
		filter["data.volume.pveUUID"] == nil || filter["data.volume.vmid"] == nil || (stamp == nil) == (res.MovingSince == nil) {
		return false, nil
	}
	if stamp == nil {
		filter["movingSince"] = res.MovingSince.Format(time.RFC3339Nano)
		return r.resources.SetFieldsOne(ctx, filter, nil, []string{"movingSince"})
	}
	ok, err := r.resources.SetFieldsOne(ctx, filter, pgdoc.M{"movingSince": *stamp}, nil)
	if ok {
		res.MovingSince = stamp
	}
	return ok, err
}

// FollowGuardedVolume is only for a move completed by this request. Never
// replace a destination row, and publish the carrier data and new external
// ID in the same conditional update that drops this acquisition's mark.
func (r *Repo) FollowGuardedVolume(ctx context.Context, old, fresh *CloudResource, merge func(map[string]any, map[string]any)) error {
	if old.UID != "" || old.MovingSince == nil || fresh.ExternalID == "" || old.ProjectID != fresh.ProjectID || old.Type != TypeVolume || fresh.Type != TypeVolume {
		return ErrRowGone
	}
	return r.db.WithTx(ctx, func(tc context.Context) error {
		if err := r.db.LockXact(tc, externalIDLock(old.ServiceID, fresh.ExternalID)); err != nil {
			return err
		}
		taken, err := r.FindByServiceIDAndExternalID(tc, old.ServiceID, fresh.ExternalID)
		if err != nil {
			return err
		}
		if taken != nil {
			return errors.New("cloud: guarded volume destination is occupied")
		}
		var cur CloudResource
		if found, err := r.resources.GetForUpdate(tc, old.ID, &cur); err != nil {
			return err
		} else if !found {
			return ErrRowGone
		}
		merge(cur.Data, fresh.Data)
		filter := guardedVolumeFilter(old)
		filter["movingSince"] = old.MovingSince.Format(time.RFC3339Nano)
		now := time.Now().UTC()
		ok, err := r.resources.SetFieldsOne(tc, filter, pgdoc.M{"externalId": fresh.ExternalID, "externalIdSince": now,
			"updatedAt": now, "data": fresh.Data}, []string{"movingSince"})
		if err == nil && !ok {
			return ErrRowGone
		}
		return err
	})
}

// SetPendingData replaces the data of res's row, by its id, while the row still has res's external id (a server create's
// build name): false when it is gone or moved on. No updatedAt compare: the row was stamped by another process, whose
// clock may run ahead of this one's.
func (r *Repo) SetPendingData(ctx context.Context, res *CloudResource, data map[string]any, t time.Time) (bool, error) {
	return r.resources.SetFieldsOne(ctx, pgdoc.M{"_id": res.ID, "externalId": res.ExternalID}, pgdoc.M{"data": data, "updatedAt": t}, nil)
}

// SetArchivedPending is SetPendingData for a create that ended after its row was let go: what it left is looked up in the
// row's archive (FindArchived). Without one nothing changes.
func (r *Repo) SetArchivedPending(ctx context.Context, rowID string, data map[string]any) error {
	if err := r.ensure(ctx); err != nil {
		return err
	}
	_, err := r.history.SetFieldsOne(ctx, pgdoc.M{"cloudResourceId": rowID, "externalId": pgdoc.M{"$regex": "^" + BuildNamePrefix}}, pgdoc.M{"data": data}, nil)
	return err
}

// FindArchived is the row with this id as it was archived, nil when it was not.
func (r *Repo) FindArchived(ctx context.Context, rowID, projectID, serviceID, kind string) (*CloudResource, error) {
	var h History
	found, err := r.history.FindOne(ctx, pgdoc.M{"cloudResourceId": rowID, "projectId": projectID, "serviceId": serviceID, "type": kind}, &h)
	if err != nil || !found {
		return nil, err
	}
	return &CloudResource{ID: rowID, UID: h.UID, ProjectID: h.ProjectID, ServiceID: h.ServiceID, ExternalID: h.ExternalID,
		Type: h.Type, Region: h.Region, Data: h.Data, CreatedAt: h.CreatedAt}, nil
}

// RetiredServers are those of the row ids whose server of this project and provider is gone: archived, with no live row.
func (r *Repo) RetiredServers(ctx context.Context, projectID, serviceID string, ids []string) ([]string, error) {
	if err := r.ensure(ctx); err != nil {
		return nil, err
	}
	var live []CloudResource
	if err := r.resources.Find(ctx, pgdoc.M{"_id": pgdoc.M{"$in": ids}}, &live); err != nil {
		return nil, err
	}
	ids = slices.DeleteFunc(slices.Clone(ids), func(id string) bool {
		return slices.ContainsFunc(live, func(cr CloudResource) bool { return cr.ID == id })
	})
	if len(ids) == 0 {
		return nil, nil // the history has no index for this: it is read only for a row that is missing
	}
	var gone []History
	err := r.history.Find(ctx, pgdoc.M{"cloudResourceId": pgdoc.M{"$in": ids}, "projectId": projectID, "serviceId": serviceID, "type": TypeServer}, &gone)
	out := make([]string, 0, len(gone))
	for _, h := range gone {
		out = append(out, h.CloudResourceID)
	}
	return out, err
}

// BackupRestoreProof is internal state on the server row, not part of the CloudResource response.
func (r *Repo) BackupRestoreProof(ctx context.Context, res *CloudResource) (string, error) {
	var stored struct {
		Proof string `json:"backupRestoreProof"`
	}
	found, err := r.resources.FindOne(ctx, backupRestoreRow(res), &stored)
	if err == nil && !found {
		err = ErrRowGone
	}
	return stored.Proof, err
}

func backupRestoreRow(res *CloudResource) pgdoc.M {
	return pgdoc.M{"_id": res.ID, "type": TypeServer, "projectId": res.ProjectID, "serviceId": res.ServiceID, "externalId": res.ExternalID}
}

// SetBackupRestoreProof records a restore on the exact server generation without replacing its inventory.
func (r *Repo) SetBackupRestoreProof(ctx context.Context, res *CloudResource, previous, proof string) error {
	filter := backupRestoreRow(res)
	filter["backupRestoreProof"] = nil
	if previous != "" {
		filter["backupRestoreProof"] = previous
	}
	var set pgdoc.M
	var unset []string
	if proof == "" {
		unset = []string{"backupRestoreProof"}
	} else {
		set = pgdoc.M{"backupRestoreProof": proof}
	}
	ok, err := r.resources.SetFieldsOne(ctx, filter, set, unset)
	if err == nil && !ok {
		return ErrRowGone
	}
	return err
}

// SetServerFault writes data.server.fault.message on a server row, by its id, while the row still carries task as
// the last accepted power task (CloudResource.PowerTask, a task digest): the one reason the row shows for a power
// task that failed after the API accepted it. false when a newer power action went through since: the stale task's
// fault is dropped. It touches nothing else of the row and ignores updatedAt (the fault is the latest word on the
// task, whatever clock stamped the row last); a sync carries it over (pve.CarryServerFault).
func (r *Repo) SetServerFault(ctx context.Context, id, task, message string) (bool, error) {
	return r.resources.SetFieldsOne(ctx, pgdoc.M{"_id": id, "powerTask": task}, pgdoc.M{"data.server.fault": map[string]any{"message": message}}, nil)
}

// SetNetworkSpeed updates only the two speed observations on the identified VM's server row. Empty removes both.
func (r *Repo) SetNetworkSpeed(ctx context.Context, rowID, vmUUID, observed string) (bool, error) {
	if vmUUID == "" {
		return false, nil
	}
	set := pgdoc.M{}
	var unset []string
	if observed == "" {
		unset = append(unset, "data.pveNetworkSpeed")
	} else {
		set["data.pveNetworkSpeed"] = observed
	}
	if n, err := strconv.Atoi(observed); err == nil && n > 0 {
		set["data.server.networkMbps"] = n
	} else {
		unset = append(unset, "data.server.networkMbps")
	}
	return r.resources.SetFieldsOne(ctx, pgdoc.M{"_id": rowID, "type": TypeServer, "data.pveUUID": vmUUID}, set, unset)
}

// SetPowerTask records task ("" for a no-op: unset) as the last accepted power task of a server row, by its id, and
// drops data.server.fault and the record of a start that is still to come (StartAgain): a new power action took over, so
// an older task's late fault is dropped by the filter in SetServerFault and the old fault goes with its task. A stop ends
// only the wish to start: the network that an interrupted rollback has to set back stays on record. ErrRowGone when no row
// took it: the caller must then not leave the task to a job, whose fault would be dropped as stale.
func (r *Repo) SetPowerTask(ctx context.Context, id, task string, stop bool) error {
	set, unset := pgdoc.M{}, []string{"data.server.fault"}
	if task == "" {
		unset = append(unset, "powerTask")
	} else {
		set["powerTask"] = task
	}
	return r.db.WithTx(ctx, func(tc context.Context) error {
		var stored restoreRecords
		found, err := r.resources.GetForUpdate(tc, id, &stored)
		if err != nil {
			return err
		}
		if !found {
			return ErrRowGone
		}
		// Cancel the restart, not the firewall repair. Older restores saved groups in startAgain only.
		if stored.Restore != nil && stored.Restore.Groups == "" && stored.Start != nil && stored.Start.Groups != "" {
			set["volumeRestore.groups"] = stored.Start.Groups
		}
		if stop && stored.Start != nil && len(stored.Start.SnapshotCards) != 0 {
			set["startAgain"] = StartAgain{VMUUID: stored.Start.VMUUID, Cards: stored.Start.Cards, SnapshotCards: stored.Start.SnapshotCards, Off: true}
		} else {
			unset = append(unset, "startAgain")
		}
		_, err = r.resources.SetByID(tc, id, set, unset)
		return err
	})
}

// SetHostedZoneState writes what Cloudflare says of a connected DNS zone, while the row is still opened with this credential.
func (r *Repo) SetHostedZoneState(ctx context.Context, id, credentialID, status string, nameservers any) (bool, error) {
	return r.resources.SetFieldsOne(ctx, pgdoc.M{"_id": id, "data.zone.credentialId": credentialID},
		pgdoc.M{"data.zone.status": status, "data.zone.nameservers": nameservers}, nil)
}

// SetDatabaseDisk writes what a reading says about the disk of a database on its row (CloudResource.DatabaseDisk), by its
// id, and touches nothing else of it. The reading names the size it is of, so one that a growth overtook is not shown.
func (r *Repo) SetDatabaseDisk(ctx context.Context, res *CloudResource, disk map[string]any) error {
	if disk["state"] == nil && disk["capacity"] == nil {
		// No disk use on this engine and no readable claims. Clear a previous reading, otherwise leave the row alone.
		if res.DatabaseDisk == nil {
			return nil
		}
		disk = nil
	}
	_, err := r.resources.SetFieldsOne(ctx, pgdoc.M{"_id": res.ID, "externalId": res.ExternalID}, pgdoc.M{"databaseDisk": disk}, nil)
	return err
}

// SetRestored dates a volume that a restore brought back, one with no row before: its data is as old as the backup, and
// the backup names it name. That is proved for the moment of the backup only: a later one can mean another disk by it.
func (r *Repo) SetRestored(ctx context.Context, res *CloudResource, name string, at time.Time) error {
	set := pgdoc.M{"dataSince": at}
	if name != "" && name != res.ExternalID {
		res.FormerIDs = append([]FormerID{{ExternalID: name, Until: at.Add(time.Second)}}, res.FormerIDs...)
		set["formerExternalIds"] = res.FormerIDs
	}
	if _, err := r.resources.SetByID(ctx, res.ID, set, nil); err != nil {
		return err
	}
	res.DataSince = &at
	return nil
}

// FindByServiceIDAndExternalID returns the cached resource, or (nil,nil).
func (r *Repo) FindByServiceIDAndExternalID(ctx context.Context, serviceID, externalID string) (*CloudResource, error) {
	var out CloudResource
	found, err := r.resources.FindOne(ctx, pgdoc.M{"serviceId": serviceID, "externalId": externalID}, &out)
	if err != nil || !found {
		return nil, err
	}
	return &out, nil
}

// FindByID looks a cloud resource up by id — returns
// (nil,nil) when absent (the admin /cloud-resource/{id} maps that to an empty {} envelope, NOT 404).
func (r *Repo) FindByID(ctx context.Context, id string) (*CloudResource, error) {
	var out CloudResource
	found, err := r.resources.Get(ctx, id, &out)
	if err != nil || !found {
		return nil, err
	}
	return &out, nil
}

// ExistsByServiceIDAndExternalID reports whether a resource with that service + external id is cached.
func (r *Repo) ExistsByServiceIDAndExternalID(ctx context.Context, serviceID, externalID string) (bool, error) {
	return r.resources.Exists(ctx, pgdoc.M{"serviceId": serviceID, "externalId": externalID})
}

// FindAllByProjectID / FindAllByUserID return every cached resource for a project or user.
func (r *Repo) FindAllByProjectID(ctx context.Context, projectID string) ([]CloudResource, error) {
	return r.findAll(ctx, pgdoc.M{"projectId": projectID})
}

func (r *Repo) FindAllByUserID(ctx context.Context, userID string) ([]CloudResource, error) {
	return r.findAll(ctx, pgdoc.M{"userId": userID})
}

// ProjectMetricRows bounds a scrape in the database, before decoding any resource data.
func (r *Repo) ProjectMetricRows(ctx context.Context, projectID string, limit int64) ([]CloudResource, error) {
	filter := pgdoc.M{"projectId": projectID, "type": pgdoc.M{"$in": []string{TypeServer, TypeDatabaseCluster, TypeKubernetesCluster, TypeLoadBalancer}}}
	var rows []CloudResource
	err := r.resources.Find(ctx, filter, &rows, pgdoc.Sort(pgdoc.Asc("_id")), pgdoc.Limit(limit))
	return rows, err
}

// ListByProjectAndType excludes services in other locations before taking a page. A missing serviceId matches $nin.
func (r *Repo) ListByProjectAndType(ctx context.Context, projectID, resourceType string, elsewhere []string, p paging.Params) ([]CloudResource, *string, *string, error) {
	filter := pgdoc.M{"projectId": projectID}
	if len(elsewhere) != 0 {
		filter["serviceId"] = pgdoc.M{"$nin": elsewhere}
	}
	if !p.Active {
		// Keep the original query and row order for full lists. The location is already filtered in the database.
		rows, err := r.findAll(ctx, filter)
		if resourceType != "" {
			rows = slices.DeleteFunc(rows, func(row CloudResource) bool { return row.Type != resourceType })
		}
		return rows, nil, nil, err
	}
	if resourceType != "" {
		filter["type"] = resourceType
	}
	return paging.Keyset(ctx, r.resources, filter, p, func(c CloudResource) string { return c.ID })
}

// PageByUserAndType keyset-pages a user-scoped resource type (KEYPAIR carries userId, blank projectId).
func (r *Repo) PageByUserAndType(ctx context.Context, userID, resourceType string, p paging.Params) ([]CloudResource, *string, *string, error) {
	filter := pgdoc.M{"userId": userID}
	if resourceType == TypeKeypair {
		filter["$or"] = []pgdoc.M{{"projectId": ""}, {"projectId": nil}}
	}
	if resourceType != "" {
		filter["type"] = resourceType
	}
	return paging.Keyset(ctx, r.resources, filter, p, func(c CloudResource) string { return c.ID })
}

// FindByProjectAndService returns the
// resources a service's billing pass iterates.
func (r *Repo) FindByProjectAndService(ctx context.Context, projectID, serviceID string) ([]CloudResource, error) {
	return r.findAll(ctx, pgdoc.M{"projectId": projectID, "serviceId": serviceID})
}

// FindByProjectAndType returns a project's cloud resources of one type (the metrics job
// reads SERVER + PORT per project).
func (r *Repo) FindByProjectAndType(ctx context.Context, projectID, resourceType string) ([]CloudResource, error) {
	return r.findAll(ctx, pgdoc.M{"projectId": projectID, "type": resourceType})
}

// FindByType returns the cached resources of one type, of every project and service.
func (r *Repo) FindByType(ctx context.Context, resourceType string) ([]CloudResource, error) {
	return r.findAll(ctx, pgdoc.M{"type": resourceType})
}

// FindByServiceAndType returns the cached resources of one type for a service — the set a sync
// pass reconciles against the live cloud list (to detect resources that vanished).
func (r *Repo) FindByServiceAndType(ctx context.Context, serviceID, resourceType string) ([]CloudResource, error) {
	return r.findAll(ctx, pgdoc.M{"serviceId": serviceID, "type": resourceType})
}

// FindByServiceProjectAndType is the PROJECT-scoped vanished-scan (filter projectId +
// serviceId + type). Reconcile uses this instead of FindByServiceAndType so a project's sync only
// ever delete-archives ITS OWN cached resources — two projects sharing a serviceId no longer clobber
// each other (the cross-project delete leak in the audit §5).
func (r *Repo) FindByServiceProjectAndType(ctx context.Context, serviceID, projectID, resourceType string) ([]CloudResource, error) {
	return r.findAll(ctx, pgdoc.M{"serviceId": serviceID, "projectId": projectID, "type": resourceType})
}

// MarkPausedBySuspension records or clears that a suspension walk paused this VM.
func (r *Repo) MarkPausedBySuspension(ctx context.Context, res *CloudResource, paused bool) error {
	if paused {
		_, err := r.resources.SetFieldsOne(ctx, matchByServiceExternal(res), pgdoc.M{"pausedBySuspension": true}, nil)
		return err
	}
	_, err := r.resources.SetFieldsOne(ctx, matchByServiceExternal(res), nil, []string{"pausedBySuspension"})
	return err
}

// FindPausedBySuspension lists the VMs a suspension walk paused and no resume has seen back yet.
func (r *Repo) FindPausedBySuspension(ctx context.Context) ([]CloudResource, error) {
	return r.findAll(ctx, pgdoc.M{"pausedBySuspension": true})
}

func (r *Repo) findAll(ctx context.Context, filter pgdoc.M) ([]CloudResource, error) {
	out := []CloudResource{}
	if err := r.resources.Find(ctx, filter, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// ArchiveMedia records the last interval in the ISO deletion transaction.
// Its live meter comes from the library, not a second cloudResource row.
func (r *Repo) ArchiveMedia(ctx context.Context, meter *CloudResource, at time.Time) error {
	if meter.Type != TypeMedia || meter.ID == "" || meter.ProjectID == "" || meter.ServiceID == "" || at.IsZero() {
		return errors.New("cloud: invalid ISO meter")
	}
	h := historyOf(meter, at)
	h.ID = meter.ID
	_, err := r.history.InsertOne(ctx, h)
	return err
}

// DeleteAndArchive hard-deletes the resource from `cloudResource` then archives it into
// `cloudResourceHistory`. The archive is idempotent per
// cloudResourceId. `now` is the archive (deletedAt) timestamp — pass time.Now().UTC().
// Both commit together: a sync that finds the row gone also finds the history its recreate guard
// (WasUserDeletedAfter) reads, so a list taken before a delete cannot write the row back.
func (r *Repo) DeleteAndArchive(ctx context.Context, res *CloudResource, now time.Time) error {
	if err := r.ensure(ctx); err != nil {
		return err
	}
	return r.db.WithTx(ctx, func(tc context.Context) error {
		if res.Type == TypeDatabaseCluster || res.Type == TypeKubernetesCluster {
			// Read the server-only cleanup binding under the lock, before DELETE.
			if err := r.archive(tc, res, now); err != nil {
				return err
			}
			_, err := r.resources.DeleteByID(tc, res.ID)
			return err
		}
		snapshot := res
		if res.ID != "" {
			var cur CloudResource
			found, err := r.resources.GetForUpdate(tc, res.ID, &cur)
			if err != nil || !found && res.Type == TypeVolume {
				return err // a superseded projection is not a second deletion
			}
			if res.Type == TypeVolume {
				if cur.Type != res.Type || cur.ProjectID != res.ProjectID || cur.ServiceID != res.ServiceID || cur.ExternalID != res.ExternalID ||
					cur.UID != "" && (cur.MovingSince != nil || res.UID != "" && cur.UID != res.UID) {
					return ErrVolumeIdentity
				}
				snapshot = &cur
			} else if found {
				snapshot = withStoredArchiveFields(res, &cur)
			}
			if _, err := r.resources.DeleteByID(tc, res.ID); err != nil {
				return err
			}
		}
		return r.archive(tc, snapshot, now)
	})
}

// EndRows archives every row that filter matches: what they stand for was deleted for good at that time
// (externalservice.DataGoneSince), so each is billed up to then, whenever this runs. Returns how many rows went.
//
// It writes them all at once, so that it reads the history once: that table has no index on cloudResourceId and is never
// pruned, and the transaction of the run that calls this has to end within the run's lease of a minute.
func (r *Repo) EndRows(ctx context.Context, filter pgdoc.M, at time.Time) (n int, err error) {
	if err := r.ensure(ctx); err != nil { // a read of a missing table would end the caller's transaction
		return 0, err
	}
	rows, err := r.findAll(ctx, filter)
	if err != nil || len(rows) == 0 {
		return 0, err
	}
	ids := make([]string, len(rows))
	for i := range rows {
		ids[i] = rows[i].ID
	}
	err = r.db.WithTx(ctx, func(tc context.Context) error {
		tx, err := r.db.Tx(tc)
		if err != nil {
			return err
		}
		// Archived is what this deletes, as it is then: a row that somebody else deletes at the same time is his to archive.
		deleted, err := tx.Query(tc, `DELETE FROM "cloudResource" WHERE id = ANY($1) RETURNING id, doc`, ids)
		if err != nil {
			return err
		}
		ended, err := pgx.CollectRows(deleted, func(row pgx.CollectableRow) (res databaseRow, err error) {
			var id string
			var doc []byte
			if err = row.Scan(&id, &doc); err == nil {
				err = pgdoc.Unmarshal(doc, id, &res)
			}
			return res, err
		})
		if err != nil {
			return err
		}
		n = len(ended)
		archived, err := r.history.Distinct(tc, "cloudResourceId", pgdoc.M{"cloudResourceId": pgdoc.M{"$in": ids}})
		if err != nil {
			return err
		}
		var serverIDs, historyIDs, docs []string
		for i := range ended {
			if ended[i].Type == TypeServer {
				serverIDs = append(serverIDs, ended[i].ID)
			}
			if ended[i].Cluster != nil {
				return ErrClusterLifecycle
			}
			if ended[i].Registration != nil {
				return ErrDatabaseRegistration
			}
			if slices.Contains(archived, ended[i].ID) {
				continue // idempotent per cloudResourceId, like archive
			}
			doc, _, err := pgdoc.Marshal(databaseArchive{History: historyOf(&ended[i].CloudResource, at), Binding: ended[i].Binding})
			if err != nil {
				return err
			}
			historyIDs, docs = append(historyIDs, pgdoc.NewID()), append(docs, string(doc))
		}
		if err := r.access.DropResources(tc, serverIDs...); err != nil {
			return err
		}
		_, err = tx.Exec(tc, `INSERT INTO "cloudResourceHistory" (id, doc) SELECT id, doc::jsonb FROM unnest($1::text[], $2::text[]) AS n(id, doc)`, historyIDs, docs)
		return err
	})
	return n, err
}

// archive writes a one-time history copy:
// no-op if a record already exists for this cloudResourceId; copies only
// cloudResourceId/region/serviceId/type/data/createdAt/handedOverAt/externalId/projectId + deletedAt.
func (r *Repo) archive(ctx context.Context, res *CloudResource, now time.Time, sourceHash ...string) error {
	if res.PendingMigration != "" {
		return errors.New("cloud: migration handover is not confirmed")
	}
	if res.Type == TypeServer {
		if err := r.access.DropResources(ctx, res.ID); err != nil {
			return err
		}
	}
	var binding *DatabaseCleanup
	if res.Type == TypeDatabaseCluster || res.Type == TypeKubernetesCluster {
		var row databaseRow
		found, err := r.resources.GetForUpdate(ctx, res.ID, &row)
		if err != nil {
			return err
		}
		if found {
			res = withStoredArchiveFields(res, &row.CloudResource)
		}
		if found && row.Cluster != nil {
			return ErrClusterLifecycle
		}
		if found && row.Registration != nil {
			if row.DatabaseMeter != nil {
				return ErrDatabaseDeleting
			}
			return ErrDatabaseRegistration
		}
		if found && row.Binding != nil {
			if !row.Binding.matches(res) || !row.Binding.matches(&row.CloudResource) {
				return errDatabaseCheck
			}
			binding = row.Binding
		}
	}
	exists, err := r.history.Exists(ctx, pgdoc.M{"cloudResourceId": res.ID})
	if err != nil {
		return err
	}
	if exists {
		return nil // idempotent per cloudResourceId
	}
	hash := ""
	if len(sourceHash) == 1 {
		hash = sourceHash[0]
	}
	h := historyOf(res, now)
	h.SourceSnapshotHash = hash
	_, err = r.history.InsertOne(ctx, databaseArchive{History: h, Binding: binding})
	return err
}

func historyOf(res *CloudResource, deletedAt time.Time) History {
	return History{
		CloudResourceID: res.ID,
		UID:             res.UID,
		VolumeBillingID: res.VolumeBillingID,
		Region:          res.Region,
		ServiceID:       res.ServiceID,
		Type:            res.Type,
		Data:            res.Data,
		CreatedAt:       res.CreationTime(),
		HandedOverAt:    res.HandedOverAt,
		ExternalID:      res.ExternalID,
		ProjectID:       res.ProjectID,
		DeletedAt:       &deletedAt,
		DatabaseMeter:   res.DatabaseMeter,
		ClusterMeter:    res.ClusterMeter,
	}
}

// WasUserDeletedAfter is the recreation guard: true iff the
// most-recent history record for (serviceId, externalId) was deleted strictly AFTER the
// sync snapshot time — i.e. the user deleted it after the cloud snapshot, so a stale sync
// must not recreate it. nil snapshot → false.
func (r *Repo) WasUserDeletedAfter(ctx context.Context, serviceID, externalID string, snapshotAt *time.Time) (bool, error) {
	if snapshotAt == nil {
		return false, nil
	}
	var h History
	found, err := r.history.FindOne(ctx, pgdoc.M{"serviceId": serviceID, "externalId": externalID}, &h,
		pgdoc.Sort(pgdoc.DescK("deletedAt", pgdoc.KTime)))
	if err != nil || !found {
		return false, err
	}
	return h.DeletedAt != nil && h.DeletedAt.After(*snapshotAt), nil
}

// typeCounts aggregates count-by-type for one scoping field (projectId/userId — internal
// callers only, never user input). Never nil.
func (r *Repo) typeCounts(ctx context.Context, field, value string) (map[string]int64, error) {
	// The table appears on first write; make counts on a fresh DB read as empty, not error.
	if err := r.resources.Ensure(ctx); err != nil {
		return nil, err
	}
	rows, err := r.db.Pool.Query(ctx,
		`SELECT doc->>'type', count(*) FROM "cloudResource" WHERE doc->>'`+field+`' = $1 GROUP BY 1`, value)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var typ *string
		var n int64
		if err := rows.Scan(&typ, &n); err != nil {
			return nil, err
		}
		t := ""
		if typ != nil {
			t = *typ
		}
		out[t] = n
	}
	return out, rows.Err()
}

// CountsForProject returns per-type counts for a project (raw, no adjustments) — backs
// ProjectStats.
func (r *Repo) CountsForProject(ctx context.Context, projectID string) (map[string]int64, error) {
	return r.typeCounts(ctx, "projectId", projectID)
}

// CountsForUser returns per-type counts for a user's identity resources (keypairs,
// app-credentials, users, credentials).
func (r *Repo) CountsForUser(ctx context.Context, userID string) (map[string]int64, error) {
	return r.typeCounts(ctx, "userId", userID)
}

// CountByType groups by
// (type, serviceId), subtracts 1 from each SECURITY_GROUP group (the default sg), sums by
// type, then add "TOTAL" = sum of all. Empty project → {"TOTAL":0}.
func (r *Repo) CountByType(ctx context.Context, projectID string) (map[string]int64, error) {
	if err := r.resources.Ensure(ctx); err != nil {
		return nil, err
	}
	rows, err := r.db.Pool.Query(ctx,
		`SELECT doc->>'type', count(*) FROM "cloudResource" WHERE doc->>'projectId' = $1`+
			` GROUP BY doc->>'type', doc->>'serviceId'`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	counter := map[string]int64{}
	var total int64
	for rows.Next() {
		var typ *string
		var c int64
		if err := rows.Scan(&typ, &c); err != nil {
			return nil, err
		}
		t := ""
		if typ != nil {
			t = *typ
		}
		if t == TypeSecurityGroup {
			c-- // the always-present default security group is not counted
		}
		counter[t] += c
		total += c
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	counter["TOTAL"] = total
	return counter, nil
}

// CountsByService reads list sizes for all of a project's providers, including rows without one.
// Like the sandbox list, skip ended sandboxes kept for billing and template builds.
func (r *Repo) CountsByService(ctx context.Context, projectID string) (map[string]map[string]int64, error) {
	if err := r.resources.Ensure(ctx); err != nil {
		return nil, err
	}
	rows, err := r.db.Pool.Query(ctx,
		`SELECT coalesce(doc->>'serviceId',''), coalesce(doc->>'type',''), count(*) FROM "cloudResource"
		 WHERE doc->>'projectId' = $1 AND (doc->>'type' IS DISTINCT FROM $2 OR
		   (doc->'data'->>'status' IS DISTINCT FROM 'DELETED' AND doc->'data'->>'kind' IS DISTINCT FROM 'build'))
		 GROUP BY 1,2`, projectID, TypeSandbox)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]map[string]int64{}
	for rows.Next() {
		var id, typ string
		var n int64
		if err := rows.Scan(&id, &typ, &n); err != nil {
			return nil, err
		}
		if out[id] == nil {
			out[id] = map[string]int64{}
		}
		out[id][typ] = n
	}
	return out, rows.Err()
}
