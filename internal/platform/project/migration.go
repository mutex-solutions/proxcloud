package project

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

type MigrationRequest struct {
	ServiceID string            `json:"serviceId"`
	ProjectID string            `json:"projectId"`
	Node      string            `json:"node"`
	Storage   string            `json:"storage"`
	Firmware  string            `json:"firmware,omitempty"`
	Disks     []string          `json:"disks"`
	Network   *MigrationNetwork `json:"network,omitempty"`
}

type Migration struct {
	ID        string          `json:"id"`
	ServiceID string          `json:"serviceId"`
	ProjectID string          `json:"projectId"`
	Node      string          `json:"node"`
	Storage   string          `json:"storage"`
	Firmware  string          `json:"firmware"`
	Disks     []migrationDisk `json:"disks"`
	VM        pve.StagedVM    `json:"vm"`
	Repair    migrationRepair `json:"repair"`
	State     string          `json:"state"`
	Reason    string          `json:"reason,omitempty"`
	Revision  int64           `json:"revision"`
	JobID     string          `json:"jobId"`
	Retry     bool            `json:"retry,omitempty"`
	WasReady  bool            `json:"wasReady"`
	Target    *GoLiveRequest  `json:"target,omitempty"`
	VCPUs     int             `json:"vcpus,omitempty"`
	RAMMb     int             `json:"ramMb,omitempty"`
	Address   *PublicIP       `json:"address,omitempty"`
	ServerID  string          `json:"serverId,omitempty"`
	Customer  *fileServer     `json:"customer,omitempty"`
	CreatedAt time.Time       `json:"createdAt"`
	UpdatedAt time.Time       `json:"updatedAt"`

	// A verified refusal permits retrying only the pool move, never a fresh copy.
	HandoverRefused bool `json:"handoverRefused,omitempty"`

	// List only: project and provider status do not change the copy or its revision.
	ProjectInactive  bool `json:"projectInactive,omitempty"`
	ProviderDisabled bool `json:"providerDisabled,omitempty"`
}

type migrationDisk struct {
	pve.StagingCopy
	UploadTask pve.UPID  `json:"uploadTask,omitempty"`
	Uploading  bool      `json:"uploading,omitempty"`
	CTime      int64     `json:"ctime"`
	UPID       pve.UPID  `json:"upid,omitempty"`
	Result     string    `json:"result,omitempty"`
	CopiedAt   time.Time `json:"copiedAt,omitzero"`
}

func (m *Migration) diskGiB() int {
	n := 0
	for _, d := range m.Disks {
		// A store may round an import up across a GiB boundary.
		n += gibUp(max(d.Bytes, m.VM.DiskBytes(d.Slot)))
		if d.EFI {
			n++ // The variables disk rounds up separately.
		}
	}
	return n
}

// Only file volumes, never an arbitrary Proxmox volume or a path on the node.
var importVolume = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9._-]*:import/[a-zA-Z0-9_][a-zA-Z0-9_.-]*\.(raw|qcow2|vmdk)$`)

// Only this reserved, generated namespace belongs to customer uploads.
var customerVolume = regexp.MustCompile(`:import/pc-customer-[0-9a-f]{24}-([0-9]|1[0-5])\.(qcow2|vmdk)$`)
var migrationStore = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9._-]*$`)
var errMigrationSource = errors.New("The import file is missing, has changed or is not a supported disk")

type migrationSource interface {
	read(ctx context.Context, node, volume string) (size, ctime int64, err error)
}

type importFiles struct{ *pve.Client }

func (f importFiles) read(ctx context.Context, node, volume string) (int64, int64, error) {
	store, _, _ := strings.Cut(volume, ":")
	rows, err := f.StorageContents(ctx, node, store, "import", 0)
	if err != nil {
		return 0, 0, err
	}
	for _, r := range rows {
		if r.VolID != volume || r.Content != "import" || r.Parent != "" || !strings.HasSuffix(volume, "."+r.Format) {
			continue
		}
		// The size of the file on disk is not a bound on its virtual size.
		size, err := f.VolumeSizeBytes(ctx, node, store, volume)
		if err != nil {
			return 0, 0, err
		}
		if size > 0 && size <= pve.MaxImportDiskGiB<<30 {
			return size, int64(r.CTime), nil
		}
	}
	return 0, 0, errMigrationSource
}

func (m *Migration) verifySource(ctx context.Context, src migrationSource, d migrationDisk) error {
	size, ctime, err := src.read(ctx, m.Node, d.Source)
	if pve.Unanswered(err) {
		return err
	}
	if err != nil || d.Bytes != size || d.CTime != ctime {
		return errMigrationSource
	}
	return nil
}

func (r *Repo) checkNoMigration(ctx context.Context, id string) error {
	open, err := r.col.DB().C("pveMigration").Exists(ctx, pgdoc.M{"projectId": id, "state": pgdoc.M{"$nin": []string{"cancelled", "live"}}})
	if open {
		return httpx.NewError(409, 409, "Finish or cancel the project's migrations before deleting it")
	}
	return err
}

func (h *Handler) migrationProject(ctx context.Context, m *Migration) (*Project, error) {
	p, err := h.svc.GetProjectByID(ctx, m.ProjectID)
	if err != nil {
		return nil, err
	}
	if !p.HasService(m.ServiceID) {
		return nil, errNotAttached(m.ServiceID)
	}
	return p, refuseNewUsage(p)
}

func (h *Handler) migrationProvider(ctx context.Context, m *Migration) (*externalservice.ExternalService, *pve.Service, error) {
	es, err := h.esSvc.Get(ctx, m.ServiceID)
	// Cleanup and confirmation still need the connection. GuardMove checks before a new move.
	if err != nil || !es.IsProxmox() || (es.IsDisabled() && m.State != "cancelling" && m.ServerID == "") || h.pveFor == nil {
		return nil, nil, httpx.BadRequest("Choose an enabled Proxmox provider")
	}
	ps, err := h.pveFor(es)
	return es, ps, err
}

func (h *Handler) CreateMigration(ctx context.Context, req MigrationRequest) (*Migration, error) {
	if req.ServiceID == "" || req.ProjectID == "" || !pve.ValidVMName(req.Node) || !migrationStore.MatchString(req.Storage) || len(req.Disks) < 1 || len(req.Disks) > 16 {
		return nil, httpx.BadRequest("Choose a project, provider, node, storage and 1 to 16 disks")
	}
	for i, vol := range req.Disks {
		if !importVolume.MatchString(vol) || customerVolume.MatchString(vol) || slices.Contains(req.Disks[:i], vol) {
			return nil, httpx.BadRequest("Choose distinct raw, qcow2 or vmdk import files")
		}
	}
	m := &Migration{ID: pgdoc.NewID(), ProjectID: req.ProjectID, ServiceID: req.ServiceID, Node: req.Node, Storage: req.Storage, State: "checking", Revision: 1, CreatedAt: time.Now().UTC()}
	m.UpdatedAt, m.Firmware = m.CreatedAt, req.Firmware
	m.defaults()
	if m.Firmware != "bios" && m.Firmware != "uefi" {
		return nil, httpx.BadRequest("Choose bios or uefi for the guest firmware")
	}
	proj, err := h.migrationProject(ctx, m)
	if err != nil {
		return nil, err
	}
	es, ps, err := h.migrationProvider(ctx, m)
	if err != nil {
		return nil, err
	}
	if err := m.planRepair(es, req.Network); err != nil {
		return nil, err
	}
	stores, err := ps.C.NodeStorages(ctx, m.Node)
	if err != nil {
		return nil, httpx.BadRequest("Cannot read storage on this node")
	}
	has := func(id, content string) bool {
		return slices.ContainsFunc(stores, func(s pve.NodeStorage) bool {
			return s.Storage == id && s.Type != "esxi" && s.Active == 1 && s.Enabled == 1 && slices.Contains(strings.Split(s.Content, ","), content)
		})
	}
	if !has(m.Storage, "images") {
		return nil, httpx.BadRequest("Choose active storage for VM disks")
	}
	for i, vol := range req.Disks {
		store, _, _ := strings.Cut(vol, ":")
		if !has(store, "import") {
			return nil, httpx.BadRequest("Choose an active import store")
		}
		size, ctime, err := (importFiles{ps.C}).read(ctx, m.Node, vol)
		if err != nil {
			return nil, httpx.BadRequest(errMigrationSource.Error())
		}
		d := pve.StagingCopy{Source: vol, Storage: m.Storage, Slot: fmt.Sprintf("virtio%d", i), Bytes: size, EFI: i == 0 && m.Firmware == "uefi"}
		m.Disks = append(m.Disks, migrationDisk{StagingCopy: d, CTime: ctime})
	}
	// Warm the same collections as a server create before the quota transaction.
	if _, err := h.pveQuotaUsage(ctx, proj.ID, es.ID); err != nil {
		return nil, errQuotaUsageUnavailable()
	}
	db := h.migrations.DB()
	err = db.WithTx(ctx, func(tc context.Context) error {
		if err := db.LockXact(tc, pveQuotaLock(es.ID, proj.ID)); err != nil {
			return err
		}
		// Serialize admission with a concurrent deletion flag. The sweep checks
		// again after the flag, when no migration can be admitted.
		var current Project
		ok, err := h.svc.repo.col.GetForUpdate(tc, proj.ID, &current)
		if err != nil {
			return err
		}
		if !ok || !current.IsEnabled() || !current.HasService(es.ID) {
			return errProjectChanged
		}
		if he := h.enforcePVEQuota(tc, &current, es, pveQuotaDemand{Servers: 1, DiskGb: m.diskGiB()}); he != nil {
			return he
		}
		if err := h.queueMigration(tc, m); err != nil {
			return err
		}
		_, err = h.migrations.InsertOne(tc, m)
		return err
	})
	return m, err
}

// A single active job. Ready and attention have no worker. An operator action
// there queues a new acquisition in the same transaction as the new revision.
func (h *Handler) queueMigration(ctx context.Context, m *Migration) error {
	kind := durablejobs.Migration
	if m.Customer != nil {
		kind = durablejobs.ServerImport
	}
	id, err := h.serverJobs.EnqueueTx(ctx, kind, fmt.Sprintf("%s:%d", m.ID, m.Revision), []byte(`{}`), 20)
	m.JobID = id
	return err
}

// Never infer an older record's plan from today's provider.
func (m *Migration) defaults() {
	if m.Firmware == "" {
		m.Firmware = "bios"
	}
	if m.Repair.ISO == "" && m.Repair.Status == "" {
		m.Repair.Status = "skipped"
	}
	// Older jobs recorded a definitive refusal only in this exact reason.
	m.HandoverRefused = m.State == "attention" && m.Customer == nil && m.WasReady && m.ServerID != "" &&
		m.VM.ProjectPool != "" && !m.VM.HandedOver && !m.unresolved() &&
		(m.HandoverRefused || m.Reason == "The VM is still in staging. Check the project and pool permissions")
}

func (h *Handler) Migrations(ctx context.Context) ([]Migration, error) {
	rows := []Migration{}
	err := h.migrations.Find(ctx, nil, &rows, pgdoc.Sort(pgdoc.Desc("createdAt")))
	projectEnabled, providerDisabled := map[string]bool{}, map[string]bool{}
	for i := range rows {
		rows[i].defaults()
		if rows[i].State == "ready" {
			projectEnabled[rows[i].ProjectID] = false
			providerDisabled[rows[i].ServiceID] = false
		}
	}
	if err != nil || len(projectEnabled) == 0 {
		return rows, err
	}
	// Migration operators need not have permission to list projects.
	var projects []Project
	filter := pgdoc.M{"_id": pgdoc.M{"$in": slices.Collect(maps.Keys(projectEnabled))}}
	if err := h.svc.repo.col.Find(ctx, filter, &projects); err != nil {
		return nil, err
	}
	for i := range projects {
		projectEnabled[projects[i].ID] = projects[i].IsEnabled()
	}
	var providers []externalservice.ExternalService
	filter = pgdoc.M{"_id": pgdoc.M{"$in": slices.Collect(maps.Keys(providerDisabled))}, "status": externalservice.StatusDisabled}
	if err := h.migrations.DB().C("externalService").Find(ctx, filter, &providers); err != nil {
		return nil, err
	}
	for i := range providers {
		providerDisabled[providers[i].ID] = true
	}
	for i := range rows {
		rows[i].ProjectInactive = rows[i].State == "ready" && !projectEnabled[rows[i].ProjectID]
		rows[i].ProviderDisabled = rows[i].State == "ready" && providerDisabled[rows[i].ServiceID]
	}
	return rows, nil
}

func (h *Handler) Migration(ctx context.Context, id string) (*Migration, error) {
	var m Migration
	ok, err := h.migrations.Get(ctx, id, &m)
	if err == nil && !ok {
		err = httpx.NotFound("Migration not found")
	}
	m.defaults()
	return &m, err
}

func (m *Migration) unresolved() bool { return m.VM.Task.Action != "" && m.VM.Task.Result == "" }

func (h *Handler) MigrationAction(ctx context.Context, id string, revision int64, retry bool) (*Migration, error) {
	var m Migration
	err := h.migrations.DB().WithTx(ctx, func(tc context.Context) error {
		ok, err := h.migrations.GetForUpdate(tc, id, &m)
		if err != nil {
			return err
		}
		if !ok {
			return httpx.NotFound("Migration not found")
		}
		m.defaults()
		idle := m.State == "ready" || m.State == "attention"
		conflict := httpx.NewError(409, 409, "This action does not match the migration or its revision")
		switch {
		case m.Revision != revision || (m.Customer != nil && retry):
			return conflict
		case retry && m.HandoverRefused:
			// Keep ServerID: goLiveStep resumes at MoveToProject, as for file imports.
			m.State, m.Reason, m.HandoverRefused = "going-live", "", false
		case m.ServerID != "" || (m.VM.Task.Action == "start" && m.State != "ready") ||
			(!idle && m.State != "checking" && m.State != "copying" && m.State != "repairing") ||
			(retry && (m.State != "attention" || m.WasReady)) || (idle && m.unresolved() && m.VM.Task.UPID == "" && !m.VM.Task.Lost()):
			return conflict
		default:
			m.State, m.Reason, m.Retry = "cancelling", "", retry
		}
		m.Revision++
		m.UpdatedAt = time.Now().UTC()
		if idle {
			if err := h.queueMigration(tc, &m); err != nil {
				return err
			}
		}
		_, err = h.migrations.Replace(tc, id, &m)
		return err
	})
	return &m, err
}
