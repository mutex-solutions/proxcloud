package media

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

const (
	Fetching = "uploading"
	Checking = "checking"
	Ready    = "ready"
	Failed   = "failed"
	Deleting = "deleting"
)

var (
	ErrNotFound = errors.New("media not found")
	ErrState    = errors.New("media operation refused in its current state")
	ErrInUse    = errors.New("media is in use by a server")
)

type Attempt struct {
	Name, Node, Storage, UPID, Backing string
	TaskNodes                          string `json:"taskNodes,omitempty"` // possible API-entry nodes, distinct from the storage node
	Size, CTime                        int64
	StartedAt                          time.Time
	Settled                            bool
}

// A claim outlives the create job if publication is uncertain. The build
// name includes a fresh nonce per attempt; neither a VMID nor a tag is unique.
type BuildClaim struct {
	ProjectID string `json:"projectId"`
	ServerID  string `json:"serverId"`
	Name      string `json:"name"`
}

// Row's internal fields (including UPID and the staging path) are never sent to
// a project. Never store a project import URL; it could be a signed URL.
// Only a catalog release can identify a fixed, public source.
type Row struct {
	ID          string       `json:"id"`
	ServiceID   string       `json:"serviceId"`
	ProjectID   string       `json:"projectId"`
	Region      string       `json:"region,omitempty"`
	Name        string       `json:"name"`
	State       string       `json:"state"`
	Size        int64        `json:"sizeBytes"`
	Offset      int64        `json:"offset"`
	SHA256      string       `json:"sha256,omitempty"`
	Source      string       `json:"source"`
	UsedBy      []string     `json:"usedBy,omitempty"`
	BuildClaims []BuildClaim `json:"buildClaims,omitempty"`
	// An accepted attach can land after a lost HTTP response. Neither an
	// empty config nor an elapsed lease proves that writer is done.
	PendingAttach map[string]string `json:"pendingAttach,omitempty"`
	// Leases of physical servers that are installed from the staged file. It stays for as long as one needs it.
	StagedFor         []string           `json:"stagedFor,omitempty"`
	AcceptedBy        string             `json:"acceptedBy"`
	AcceptedAt        time.Time          `json:"acceptedAt"`
	ReadyAt           time.Time          `json:"readyAt,omitempty"`
	Volume            string             `json:"volume,omitempty"`
	Node              string             `json:"node,omitempty"`
	ClusterKey        string             `json:"clusterKey"`
	StagingBytes      int64              `json:"stagingBytes"`
	Attempts          []Attempt          `json:"attempts,omitempty"`
	StageVolume       string             `json:"stageVolume,omitempty"`
	StageInode        string             `json:"stageInode,omitempty"`
	StageDigest       string             `json:"stageDigest,omitempty"`
	UploadStore       string             `json:"uploadStore,omitempty"`
	UploadRevision    string             `json:"uploadRevision,omitempty"`
	UploadUntil       int64              `json:"uploadUntil,omitempty"`      // Unix seconds, advanced only by committed appends
	CatalogReleaseID  string             `json:"catalogReleaseId,omitempty"` // identifies admission, not verified provenance
	CatalogProvenance *CatalogProvenance `json:"catalogProvenance,omitempty"`
	CatalogLicence    *CatalogLicence    `json:"catalogLicence,omitempty"`
}

// Meter projects only a provider-confirmed copy. A delete request does not end
// billing: the file can still be present until removal is confirmed.
func (r Row) Meter() *cloud.CloudResource {
	if r.ProjectID == "" || r.Source == CatalogSource || r.ID == "" || r.ServiceID == "" ||
		r.State != Ready && r.State != Deleting || r.ReadyAt.IsZero() || r.Volume == "" || r.Size <= 0 || r.InFlight() {
		return nil
	}
	id := "media-" + r.ID
	return &cloud.CloudResource{ID: id, ExternalID: id, ServiceID: r.ServiceID, ProjectID: r.ProjectID, Region: r.Region,
		Type: cloud.TypeMedia, CreatedAt: &r.ReadyAt, Data: map[string]any{"name": r.Name, "sizeBytes": r.Size}}
}

func (r Row) QuotaBytes() int64 {
	// A failed row normally holds nothing, but it can still own an unsettled
	// provider attempt, a provider volume, or staging bytes whose cleanup has
	// not finished. Release quota only after every such hold is gone.
	held := max(r.StagingBytes, int64(0))
	if r.State != Failed || r.Volume != "" {
		held = max(held, r.Size)
	}
	for _, a := range r.Attempts {
		if !a.Settled || r.Volume != "" && r.Volume == a.Storage+":iso/"+a.Name {
			held = max(held, r.Size, a.Size)
		}
	}
	return held
}

func (r Row) InFlight() bool {
	return slices.ContainsFunc(r.Attempts, func(a Attempt) bool { return !a.Settled })
}

type Repo struct{ col *pgdoc.Store }

func NewRepo(db *pgdoc.DB) *Repo { return &Repo{col: db.C("pveCustomerMedia")} }
func (r *Repo) Ensure(ctx context.Context) error {
	if err := r.col.Ensure(ctx); err != nil {
		return err
	}
	return cloud.NewRepo(r.col.DB()).Ensure(ctx)
}

// AdmissionLock is held by the transaction that adds a row: all rows share one staging budget. The removal of a provider
// takes it too (ProviderHeld), so no row appears for a provider that is being removed.
const AdmissionLock = "pve-customer-media-staging"

// ProviderHeld reports whether the provider still owns a row, project or catalog, in any state: its cleanup needs the
// provider. Call it in the transaction that removes the provider.
func (r *Repo) ProviderHeld(ctx context.Context, serviceID string) (bool, error) {
	if err := r.col.DB().LockXact(ctx, AdmissionLock); err != nil {
		return false, err
	}
	return r.col.Exists(ctx, pgdoc.M{"serviceId": serviceID})
}

func (r *Repo) List(ctx context.Context, filter pgdoc.M) ([]Row, error) {
	rows := []Row{}
	err := r.col.Find(ctx, filter, &rows)
	return rows, err
}

// ProjectCount mirrors admission across all providers and all states. Catalog rows have no project.
func (r *Repo) ProjectCount(ctx context.Context, projectID string) (int64, error) {
	if projectID == "" {
		return 0, ErrState
	}
	return r.col.Count(ctx, pgdoc.M{"projectId": projectID})
}

func (r *Repo) OpenUploadCount(ctx context.Context, projectID string) (int64, error) {
	return r.col.Count(ctx, pgdoc.M{"projectId": projectID, "source": UploadSource, "state": Fetching, "stagingBytes": pgdoc.M{"$gt": 0}})
}

// RecoveryPage walks past quarantined operations instead of repeatedly
// spending a whole pass on the same unavailable provider.
func (r *Repo) RecoveryPage(ctx context.Context, after, volume string, now time.Time, limit int64) ([]Row, error) {
	work := []pgdoc.M{{"state": pgdoc.M{"$in": []string{Checking, Deleting}}}}
	if volume != "" {
		work = append(work,
			pgdoc.M{"stageVolume": volume, "source": UploadSource, "uploadUntil": pgdoc.M{"$gt": 0, "$lte": now.Unix()}},
			pgdoc.M{"stageVolume": volume, "source": pgdoc.M{"$in": []string{URLSource, CatalogSource}}, "stagingBytes": pgdoc.M{"$gt": 0}},
			pgdoc.M{"stageVolume": volume, "stagedFor": pgdoc.M{"$exists": true}})
	}
	var rows []Row
	err := r.col.Find(ctx, pgdoc.M{"id": pgdoc.M{"$gt": after}, "$or": work}, &rows, pgdoc.Sort(pgdoc.Asc("_id")), pgdoc.Limit(limit))
	return rows, err
}

func (r *Repo) UploadHold(ctx context.Context, serviceID string) error {
	rows, err := r.List(ctx, pgdoc.M{"serviceId": serviceID, "state": Checking})
	if err != nil {
		return err
	}
	if len(rows) != 0 {
		return ErrUploadHold
	}
	return nil
}

var ErrUploadHold = errors.New("an ISO copy may still occupy the provider's spool: reconcile it before uploading more data")

// Insert is called inside the same transaction as the quota and staging checks.
func (r *Repo) Insert(ctx context.Context, row *Row) error {
	_, err := r.col.InsertOne(ctx, row)
	return err
}

func (r *Repo) Get(ctx context.Context, serviceID, projectID, id string) (row Row, err error) {
	found, err := r.col.Get(ctx, id, &row)
	if err == nil && (!found || !row.inScope(serviceID, projectID, id)) {
		err = ErrNotFound
	}
	return row, err
}

func (r Row) inScope(service, owner, id string) bool {
	return service != "" && id != "" && r.ServiceID == service && r.ProjectID == owner && r.ID == id
}

func (r *Repo) Edit(ctx context.Context, serviceID, projectID, id string, apply func(*Row) error) (row Row, err error) {
	err = r.col.DB().WithTx(ctx, func(ctx context.Context) error {
		found, err := r.col.GetForUpdate(ctx, id, &row)
		if err != nil {
			return err
		}
		if !found || !row.inScope(serviceID, projectID, id) {
			return ErrNotFound
		}
		if err := apply(&row); err != nil {
			return err
		}
		_, err = r.col.Replace(ctx, id, &row)
		return err
	})
	return row, err
}

func (row *Row) addClaim(server string) error {
	if server == "" || !row.CustomerReady() {
		return ErrState
	}
	if !slices.Contains(row.UsedBy, server) {
		row.UsedBy = append(row.UsedBy, server)
	}
	return nil
}

func (row *Row) dropClaim(server string) {
	row.UsedBy = slices.DeleteFunc(row.UsedBy, func(s string) bool { return s == server })
	row.BuildClaims = slices.DeleteFunc(row.BuildClaims, func(b BuildClaim) bool { return b.ServerID == server })
}

// BindBuild moves the claim to this attempt under the same lock as its job
// checkpoint. A sweep of the previous attempt cannot free it; if one already
// did, the job claims the disc again.
func (row *Row) BindBuild(b BuildClaim) error {
	if b.ProjectID == "" || b.ServerID == "" || b.Name == "" || row.ProjectID != "" && row.ProjectID != b.ProjectID {
		return ErrState
	}
	if !slices.Contains(row.UsedBy, b.ServerID) {
		if err := row.addClaim(b.ServerID); err != nil {
			return err
		}
	}
	row.BuildClaims = slices.DeleteFunc(row.BuildClaims, func(old BuildClaim) bool { return old.ServerID == b.ServerID })
	row.BuildClaims = append(row.BuildClaims, b)
	return nil
}

// BuildDiscs lists the discs a server build of the project has claimed.
func (r *Repo) BuildDiscs(ctx context.Context, service, project string) ([]Row, error) {
	return r.List(ctx, pgdoc.M{"serviceId": service, "buildClaims": pgdoc.M{"$contains": pgdoc.M{"projectId": project}}})
}

// BuildGone follows confirmed destruction of an unfinished VM. Match the
// exact attempt again under each disc's lock, including on shared catalog rows.
func (r *Repo) BuildGone(ctx context.Context, service, project, name string) error {
	if service == "" || project == "" || name == "" {
		return ErrState
	}
	rows, err := r.List(ctx, pgdoc.M{"serviceId": service, "buildClaims": pgdoc.M{"$contains": pgdoc.M{"projectId": project, "name": name}}})
	if err != nil {
		return err
	}
	for _, row := range rows {
		if row.ProjectID != "" && row.ProjectID != project {
			continue
		}
		_, err := r.Edit(ctx, service, row.ProjectID, row.ID, func(cur *Row) error {
			for _, b := range cur.BuildClaims {
				if b.ProjectID == project && b.Name == name && cur.PendingAttach[b.ServerID] == "" {
					cur.dropClaim(b.ServerID)
					break
				}
			}
			return nil
		})
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
	}
	return nil
}

// Claim serializes against delete. A VM writer must acquire this before any
// config task; release only once the reference is proven absent.
func (r *Repo) Claim(ctx context.Context, serviceID, owner, id, server string, add bool) error {
	_, err := r.Edit(ctx, serviceID, owner, id, func(row *Row) error {
		if add {
			return row.addClaim(server)
		}
		if server == "" || row.PendingAttach[server] != "" {
			return ErrState
		}
		row.dropClaim(server)
		return nil
	})
	return err
}

// AttachIntent claims the disc and records the nonce together immediately before
// the POST. A late acknowledgement cannot clear a newer operation.
func (r *Repo) AttachIntent(ctx context.Context, service, owner, id, server, nonce string, begin bool) error {
	_, err := r.Edit(ctx, service, owner, id, func(row *Row) error {
		return row.AttachIntent(server, nonce, begin)
	})
	return err
}

func (row *Row) AttachIntent(server, nonce string, begin bool) error {
	if nonce == "" || server == "" || row.State != Ready {
		return ErrState
	}
	if !begin {
		if row.PendingAttach[server] != nonce || !slices.Contains(row.UsedBy, server) {
			return ErrState
		}
		delete(row.PendingAttach, server)
		return nil
	}
	if row.PendingAttach[server] != "" {
		return ErrState
	}
	if err := row.addClaim(server); err != nil {
		return err
	}
	if row.PendingAttach == nil {
		row.PendingAttach = map[string]string{}
	}
	row.PendingAttach[server] = nonce
	return nil
}

// ReleaseExcept follows a verified current + pending config. The caller
// serializes writes to this immutable server ID.
// Catalog claims belong to many projects; never clear the entire list.
func (r *Repo) ReleaseExcept(ctx context.Context, service, project, server string, keep []string) error {
	return r.releaseClaims(ctx, service, project, server, keep, false)
}

// Ejected frees every disc of a server, with an attach that was never confirmed. The caller holds the server's
// admission lock, found no task on the stopped server and read both CD slots empty in its current and pending config.
// A write that still lands after that cannot boot or lose a file: a start claims the disc again or drops it, and a
// removal refuses a file that any VM config names.
func (r *Repo) Ejected(ctx context.Context, service, project, server string) error {
	return r.releaseClaims(ctx, service, project, server, nil, true)
}

// A confirmed destroy invalidates the old digest, even for a delayed POST. keep are the ids of discs that stay claimed.
func (r *Repo) ServerGone(ctx context.Context, service, project, server string, keep ...string) error {
	return r.releaseClaims(ctx, service, project, server, keep, true)
}

// RetiredClaims are the discs that servers of the project still hold although their rows were archived, by server: the sync
// retires a server that is gone from the provider, and an API can stop between the destroy of a server and ServerGone.
func (r *Repo) RetiredClaims(ctx context.Context, service, project string) (map[string][]Row, error) {
	if service == "" || project == "" {
		return nil, ErrState
	}
	rows, err := r.List(ctx, pgdoc.M{"serviceId": service, "projectId": pgdoc.M{"$in": []string{project, ""}}, "usedBy": pgdoc.M{"$exists": true}})
	if err != nil {
		return nil, err
	}
	held := map[string][]Row{}
	for _, row := range rows {
		for _, server := range row.UsedBy {
			held[server] = append(held[server], row)
		}
	}
	if len(held) == 0 {
		return nil, nil
	}
	gone, err := cloud.NewRepo(r.col.DB()).RetiredServers(ctx, project, service, slices.Collect(maps.Keys(held)))
	maps.DeleteFunc(held, func(server string, _ []Row) bool { return !slices.Contains(gone, server) })
	return held, err
}

// ServerHasClaim includes catalog claims even when the provider's offer is closed.
func (r *Repo) ServerHasClaim(ctx context.Context, service, project, server string) (bool, error) {
	rows, err := r.serverClaims(ctx, service, project, server)
	return len(rows) > 0, err
}

func (r *Repo) serverClaims(ctx context.Context, service, project, server string) ([]Row, error) {
	if service == "" || project == "" || server == "" {
		return nil, ErrState
	}
	rows, err := r.List(ctx, pgdoc.M{"serviceId": service, "usedBy": pgdoc.M{"$contains": server}})
	return slices.DeleteFunc(rows, func(row Row) bool { return row.ProjectID != "" && row.ProjectID != project }), err
}

func (r *Repo) releaseClaims(ctx context.Context, service, project, server string, keep []string, settled bool) error {
	rows, err := r.serverClaims(ctx, service, project, server)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if slices.Contains(keep, row.ID) {
			continue
		}
		_, err := r.Edit(ctx, service, row.ProjectID, row.ID, func(current *Row) error {
			if !settled && current.PendingAttach[server] != "" {
				return ErrState
			}
			delete(current.PendingAttach, server)
			current.dropClaim(server)
			return nil
		})
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
	}
	return nil
}

func (r *Repo) Delete(ctx context.Context, serviceID, owner, id string) error {
	return r.deleteProject(ctx, serviceID, owner, id, "", time.Time{})
}

// ForgetCheckingCopy drops only an unbilled journal after an operator confirmed storage loss and the copy stopped.
func (r *Repo) ForgetCheckingCopy(ctx context.Context, original Row) error {
	return r.delete(ctx, original.ServiceID, original.ProjectID, original.ID, time.Time{}, func(row *Row) error {
		if row.HasClaims() || len(row.StagedFor) != 0 {
			return ErrInUse
		}
		if row.State != Checking || row.StagingBytes != 0 || row.Volume != "" || row.ClusterKey != original.ClusterKey ||
			!slices.Equal(row.Attempts, original.Attempts) {
			return ErrState
		}
		return nil
	})
}

// DeleteStored is only called after the provider confirmed this exact volume
// is gone. The last charge and the disappearance of its live row commit together.
func (r *Repo) DeleteStored(ctx context.Context, row Row, goneAt time.Time) error {
	if row.Volume == "" || goneAt.IsZero() {
		return ErrState
	}
	return r.deleteProject(ctx, row.ServiceID, row.ProjectID, row.ID, row.Volume, goneAt)
}

func (r *Repo) deleteProject(ctx context.Context, serviceID, owner, id, goneVolume string, goneAt time.Time) error {
	if owner == "" {
		return ErrState // the project path never deletes catalog rows
	}
	return r.delete(ctx, serviceID, owner, id, goneAt, func(row *Row) error {
		if row.HasClaims() {
			return ErrInUse
		}
		if row.State != Deleting || row.InFlight() || row.StagingBytes != 0 || row.Volume != goneVolume {
			return fmt.Errorf("%w: files or reservations remain", ErrState)
		}
		return nil
	})
}

func (r *Repo) delete(ctx context.Context, serviceID, owner, id string, goneAt time.Time, check func(*Row) error) error {
	return r.col.DB().WithTx(ctx, func(ctx context.Context) error {
		row, err := r.Edit(ctx, serviceID, owner, id, check)
		if err != nil {
			return err
		}
		if meter := row.Meter(); meter != nil {
			if err := cloud.NewRepo(r.col.DB()).ArchiveMedia(ctx, meter, goneAt); err != nil {
				return err
			}
		}
		_, err = r.col.DeleteByID(ctx, row.ID)
		return err
	})
}
