package project

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/safeurl"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

const fileServerLimit = 20 * time.Hour

// Customer requests never name a store, node, import volume or address. A link
// (often signed) exists only in the sealed job payload, not in either API row.
type fileServer struct {
	RowID   string       `json:"rowId"`
	Cleaned bool         `json:"cleaned,omitempty"`
	Profile string       `json:"profile"`
	Subnet  string       `json:"subnet,omitempty"`
	By      string       `json:"by"`
	ByName  string       `json:"byName"`
	Files   []serverDisk `json:"files"`
}

type serverDisk struct {
	Format      string `json:"format"`
	Checksum    string `json:"checksum,omitempty"`
	UploadBytes int64  `json:"uploadBytes,omitempty"`
	URL         string `json:"url,omitempty"`
}

type fileLinks struct {
	Key  string `json:"key"`
	Blob []byte `json:"blob"`
}

func (h *Handler) SetServerFileKeys(keys *textcrypt.BlobKeys) { h.fileKeys = keys }

func (m *Migration) linkAAD() []byte {
	return []byte("server-disks\x00" + m.ServiceID + "\x00" + m.ProjectID + "\x00" + m.ID)
}

func (d serverDisk) algorithm() string {
	switch len(d.Checksum) {
	case 64:
		return "sha256"
	case 128:
		return "sha512"
	}
	return ""
}

func (m *Migration) planFiles(keys *textcrypt.BlobKeys, data map[string]any) ([]byte, error) {
	var request struct {
		Name       string   `json:"name"`
		Flavor     string   `json:"flavorId"`
		NetworkIDs []string `json:"networkIds"`
		NICs       []struct {
			UUID   string `json:"uuid"`
			Subnet string `json:"subnet"`
		} `json:"networkInterfaces"`
		Root struct {
			Type string `json:"type"`
		} `json:"rootVolume"`
		Import struct {
			Disks    []serverDisk `json:"disks"`
			Firmware string       `json:"firmware"`
			Start    *bool        `json:"start"`
		} `json:"import"`
	}
	delete(data, "networkMbps") // read-only, as on a create from an image
	b, err := json.Marshal(data)
	if err != nil || json.Unmarshal(b, &request, json.RejectUnknownMembers(true)) != nil || len(request.Import.Disks) < 1 || len(request.Import.Disks) > 16 || len(request.NetworkIDs)+len(request.NICs) != 1 || request.Flavor == "" {
		return nil, httpx.BadRequest("Choose a CPU flavor, one private network and 1 to 16 disk files instead of an image")
	}
	if he := vmNameErr(request.Name); he != nil {
		return nil, he
	}
	m.Firmware = cmp.Or(request.Import.Firmware, "bios")
	if m.Firmware != "bios" && m.Firmware != "uefi" {
		return nil, httpx.BadRequest("Choose bios or uefi for the guest firmware")
	}
	m.Customer = &fileServer{Profile: request.Root.Type, Files: request.Import.Disks}
	m.Target = &GoLiveRequest{ID: m.ID, ProjectID: m.ProjectID, Name: request.Name, FlavorID: request.Flavor, Start: request.Import.Start}
	if len(request.NICs) == 1 {
		m.Target.NetworkID, m.Customer.Subnet = request.NICs[0].UUID, request.NICs[0].Subnet
	} else {
		m.Target.NetworkID = request.NetworkIDs[0]
	}
	links := make([]string, len(m.Customer.Files))
	var sealed fileLinks
	hasLinks := false
	for i, d := range m.Customer.Files {
		if he := validateImageDisk(d.Format, d.Checksum, d.algorithm()); he != nil {
			return nil, he
		}
		if d.URL == "" {
			if d.UploadBytes <= 0 || d.UploadBytes > pve.MaxImportDiskGiB<<30 {
				return nil, httpx.BadRequest("Upload a nonempty disk of at most 200 GiB")
			}
			m.State = "uploading"
			continue
		}
		u, err := url.Parse(d.URL)
		if err != nil || d.UploadBytes != 0 || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.User != nil {
			return nil, httpx.BadRequest("Use an HTTP or HTTPS link without credentials, or upload a file")
		}
		links[i], m.Customer.Files[i].URL, hasLinks = d.URL, "", true
	}
	if hasLinks {
		plain, _ := json.Marshal(links)
		if len(plain) > 48_000 {
			return nil, httpx.BadRequest("The disk links are too long")
		}
		sealed.Key, sealed.Blob, err = keys.Seal(plain, m.linkAAD())
		if err != nil {
			return nil, httpx.NewError(503, 503, "Disk links cannot be stored securely at this location")
		}
	}
	return json.Marshal(sealed)
}

func (m *Migration) linkedDisk(keys *textcrypt.BlobKeys, payload []byte, i int) (string, error) {
	var sealed fileLinks
	var links []string
	if json.Unmarshal(payload, &sealed) != nil {
		return "", errMigrationSource
	}
	plain, err := keys.Open(sealed.Key, sealed.Blob, m.linkAAD())
	if err != nil || json.Unmarshal(plain, &links) != nil || i >= len(links) || links[i] == "" {
		return "", errMigrationSource
	}
	return links[i], nil
}

func (m *Migration) fileOffer(es *externalservice.ExternalService) bool {
	return es.IsProxmox() && !es.IsDisabled() && es.Offered("compute") && es.Offered("server-import") && es.ServiceEnabledInRegion("compute", es.PVERegion()) &&
		migrationStore.MatchString(es.PVEImportStorage()) && m.pinRepairCD(es) == nil && m.Repair.ISO != ""
}

// The switch alone does not install a CD. Check the listing here; the job
// verifies the pinned digest before staging and again before the tools boot.
func (h *Handler) offersFileServers(ctx context.Context, es *externalservice.ExternalService) bool {
	m := Migration{ServiceID: es.ID}
	if !m.fileOffer(es) || h.pveFor == nil || h.serverJobs == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	ps, err := h.pveFor(es)
	if err != nil {
		return false
	}
	caps, err := ps.C.DetectStorage(ctx)
	if err != nil {
		return false
	}
	files, iso := caps[es.PVEImportStorage()], caps[es.PVEBootISOStorage()]
	if !files.HasContent("import") || !iso.HasContent("iso") {
		return false
	}
	for node, st := range files.Nodes {
		if !st.Active || !iso.Nodes[node].Active {
			continue
		}
		if m.listsRepairCD(ctx, ps, node, iso.Storage) {
			return true
		}
	}
	return false
}

func (m *Migration) listsRepairCD(ctx context.Context, ps *pve.Service, node, store string) bool {
	rows, err := ps.C.StorageContents(ctx, node, store, "iso", 0)
	if err != nil {
		return false
	}
	for _, r := range rows {
		if r.VolID == m.Repair.ISO && r.Content == "iso" && r.Size > 0 && (r.SHA256 == "" || strings.EqualFold(r.SHA256, m.Repair.SHA256)) {
			return true
		}
	}
	return false
}

func (h *Handler) queueFileServer(ctx context.Context, u *user.User, proj *Project, es *externalservice.ExternalService, data map[string]any) (*cloud.CloudResource, error) {
	now := time.Now().UTC()
	m := &Migration{ID: pgdoc.NewID(), ServiceID: es.ID, ProjectID: proj.ID, State: "checking", Revision: 1, CreatedAt: now, UpdatedAt: now}
	off := httpx.Forbidden("Servers from disk files are not offered at this location")
	if !m.fileOffer(es) || h.serverJobs == nil || h.pveReservations == nil {
		return nil, off
	}
	payload, err := m.planFiles(h.fileKeys, data)
	if err != nil {
		return nil, err
	}
	t, c := m.Target, m.Customer
	c.By, c.ByName = u.Sub, u.FirstName
	fl, he := h.pveFlavorOf(ctx, t.FlavorID)
	if he != nil {
		return nil, he
	}
	if fl.GPUCount != 0 || fl.VCPUs <= 0 || fl.RAMMb <= 0 {
		return nil, httpx.BadRequest("Choose a CPU flavor")
	}
	m.VCPUs, m.RAMMb = fl.VCPUs, fl.RAMMb
	_, ps, err := h.migrationProvider(ctx, m)
	if err != nil {
		return nil, err
	}
	if _, err = h.migrationNetwork(ctx, &pve.Staging{Service: ps}, es, proj, t.NetworkID, m); err != nil {
		return nil, err
	}
	if err = h.publicIPs.col.Ensure(ctx); err != nil {
		return nil, err
	}
	if h.idempotency != nil {
		if err = h.idempotency.Ensure(ctx); err != nil {
			return nil, err
		}
	}
	if err = egressStore(h.cloud.DB()).Ensure(ctx); err != nil {
		return nil, err
	}
	ctx, es, unlock, err := h.placeLockFresh(ctx, es, ps)
	if err != nil {
		return nil, err
	}
	defer unlock()
	ctx = kamajiReadOnce(ctx)
	if !m.fileOffer(es) {
		return nil, off
	}
	c.Profile = cmp.Or(c.Profile, fl.StorageProfile, es.PVEDefaultStorageProfile())
	profile, ok := es.PVEStorageProfiles()[c.Profile]
	if !ok || !profile.BootDisk() {
		return nil, httpx.BadRequest("Choose a storage type for boot disks")
	}
	caps, err := ps.C.DetectStorage(ctx)
	if err != nil {
		return nil, upstreamErr(computeBackend, err)
	}
	files, iso := caps[es.PVEImportStorage()], caps[es.PVEBootISOStorage()]
	if !files.HasContent("import") || !iso.HasContent("iso") {
		return nil, off
	}
	storage := profile.Placement(caps)
	for node := range storage {
		if !files.Nodes[node].Active || !iso.Nodes[node].Active || !caps[profile.StorageFor(node)].HasContent("images") ||
			!m.listsRepairCD(ctx, ps, node, iso.Storage) {
			delete(storage, node)
		}
	}
	pending, err := h.PendingVMs(ctx, es)
	if err != nil {
		return nil, errQuotaUsageUnavailable()
	}
	nodes, err := ps.C.Nodes(ctx)
	if err != nil {
		return nil, upstreamErr(computeBackend, err)
	}
	vms, err := ps.C.ClusterResources(ctx, "vm")
	if err != nil {
		return nil, upstreamErr(computeBackend, err)
	}
	reserve, err := ps.ReserveMem(ctx, vms)
	if err != nil {
		return nil, upstreamErr(computeBackend, err)
	}
	m.Node, err = pve.PickNode(nodes, append(vms, pending(vms)...), pve.SchedReq{
		VCPUs: max(2, m.VCPUs), RAMMb: int64(max(4096, m.RAMMb)), OvercommitCPU: es.PVEOvercommitCPU(),
		Storage: storage, HeadroomPct: es.PVEStorageHeadroomPct(), ReserveMem: reserve,
	})
	if err != nil {
		return nil, httpx.NewError(409, 409, "No node has room for this server and its repair CD")
	}
	m.Storage = profile.StorageFor(m.Node)
	for i, d := range c.Files {
		source := fmt.Sprintf("%s:import/pc-customer-%s-%d.%s", files.Storage, m.ID, i, d.Format)
		m.Disks = append(m.Disks, migrationDisk{StagingCopy: pve.StagingCopy{Source: source, Storage: m.Storage, Slot: fmt.Sprintf("virtio%d", i), EFI: i == 0 && m.Firmware == "uefi"}})
	}
	if _, err = h.pveQuotaUsage(ctx, proj.ID, es.ID); err != nil {
		return nil, errQuotaUsageUnavailable()
	}
	var row *cloud.CloudResource
	db := h.migrations.DB()
	err = db.WithTx(ctx, func(tc context.Context) error {
		if err := db.LockXact(tc, pveQuotaLock(es.ID, proj.ID)); err != nil {
			return err
		}
		var current Project
		ok, err := h.svc.repo.col.GetForUpdate(tc, proj.ID, &current)
		if err != nil {
			return err
		}
		if !ok || !current.IsEnabled() || !current.HasService(es.ID) {
			return errProjectChanged
		}
		var provider externalservice.ExternalService
		ok, err = db.C("externalService").GetForUpdate(tc, es.ID, &provider)
		if err != nil {
			return err
		}
		if !ok || !m.fileOffer(&provider) || provider.PVEImportStorage() != files.Storage || provider.PVEStorageProfiles()[c.Profile].StorageFor(m.Node) != m.Storage {
			return off
		}
		if he := h.enforcePVEQuota(tc, &current, &provider, pveQuotaDemand{Servers: 1, VCPUs: m.VCPUs, RAMMb: m.RAMMb, DiskGb: m.diskGiB()}); he != nil {
			return he
		}
		markCreateDispatch(tc, es.ID, cloud.TypeServer, "")
		m.JobID, err = h.serverJobs.EnqueueTx(tc, durablejobs.ServerImport, m.ID+":1", payload, 20)
		if err != nil {
			return err
		}
		data := pendingServerData(m.fileRequest(), "BUILD", "")
		data["jobId"] = m.JobID
		row, err = h.cloud.Insert(tc, &cloud.CloudResource{
			ServiceID: es.ID, ProjectID: proj.ID, Region: h.pveRegion(proj, es), Type: cloud.TypeServer,
			ExternalID: pve.NewBuildName(), Data: data, UpdatedAt: &now, Info: &cloud.Info{CreatedAt: &now, UpdatedAt: &now},
		})
		if err != nil {
			return err
		}
		c.RowID = row.ID
		_, err = h.migrations.InsertOne(tc, m)
		if err != nil {
			return err
		}
		return h.bindQueuedCreate(tc, row, m.JobID, now)
	})
	if a, _ := ctx.Value(createAttemptKey{}).(*createAttempt); err == nil && a != nil {
		a.queued = true
	}
	return row, err
}

func (m *Migration) fileRequest() pve.CreateServerReq {
	return pve.CreateServerReq{Name: m.Target.Name, ImageSlug: "import", Spec: pve.ServerSpec{Slug: m.Target.FlavorID}}
}

// Uploads use the pending server ID, not a path or a reusable volume handle.
func (h *Handler) uploadServerDisk(w http.ResponseWriter, r *http.Request) {
	u, ok := h.principal(w, r)
	if !ok {
		return
	}
	p, ok := h.project(w, r, u, rbac.ProjectCloudResourceManage)
	if !ok {
		return
	}
	i, err := strconv.Atoi(chi.URLParam(r, "slot"))
	if err != nil || i < 0 || i >= 16 || r.ContentLength <= 0 || r.ContentLength > pve.MaxImportDiskGiB<<30 {
		h.fail(w, httpx.BadRequest("Provide a disk number and the file length, up to 200 GiB"))
		return
	}
	// A stalled browser must not hold the upload slot indefinitely.
	ctl := http.NewResponseController(w)
	if ctl.SetReadDeadline(time.Now().Add(pve.ImportTimeout)) == nil {
		defer ctl.SetReadDeadline(time.Time{})
	}
	ctx, cancel := context.WithCancelCause(r.Context())
	defer cancel(nil)
	body := newImportBody(r.Body, func(cause error) {
		cancel(cause)
		// Cancelling the upload to Proxmox does not interrupt an incoming read.
		_ = ctl.SetReadDeadline(time.Now())
	})
	err = h.receiveServerDisk(ctx, p.ID, chi.URLParam(r, "resourceId"), i, r.ContentLength, body)
	if err != nil {
		h.fail(w, err)
		return
	}
	httpx.OK(w, map[string]bool{"uploaded": true})
}

func (h *Handler) receiveServerDisk(ctx context.Context, projectID, rowID string, i int, size int64, body io.Reader) error {
	var m Migration
	if h.migrations == nil {
		return httpx.NotFound("Server not found")
	}
	ok, err := h.migrations.FindOne(ctx, pgdoc.M{"projectId": projectID, "customer.rowId": rowID}, &m)
	if err != nil {
		return err
	}
	if !ok || m.Customer == nil || i < 0 || i >= len(m.Disks) || size <= 0 || m.Customer.Files[i].UploadBytes != size {
		return httpx.NotFound("Server disk not found")
	}
	if m.State == "cancelling" || m.State == "cancelled" || m.State == "attention" {
		return httpx.NewError(409, 409, "This disk import failed. Create the server again")
	}
	if m.Disks[i].Bytes > 0 {
		return nil // A lost response is safe to replay, never overwrite.
	}
	if m.Disks[i].Uploading || m.State != "uploading" || time.Since(m.CreatedAt) >= fileServerLimit {
		return httpx.NewError(409, 409, "This server is no longer waiting for files")
	}
	if _, err = h.migrationProject(ctx, &m); err != nil {
		return err
	}
	es, ps, err := h.migrationProvider(ctx, &m)
	if err != nil {
		return err
	}
	err = h.transferDisk(ctx, &m, nil, es, ps, i, body, size)
	if err != nil {
		if errors.Is(err, pve.ErrStagingBusy) {
			return httpx.NewError(409, 409, "The upload slot is busy. Try this disk again in a moment.").WithDetails(map[string]any{"reason": "upload_busy"})
		}
		if m.Disks[i].Uploading || m.Disks[i].Bytes > 0 {
			m.State, m.Reason = "cancelling", err.Error()
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
			defer cancel()
			if saveErr := h.saveFileDisk(cleanup, &m, nil, es, 0); saveErr != nil && !errors.Is(saveErr, errMigrationChanged) {
				return saveErr
			}
		}
		var he *httpx.HTTPError
		if errors.As(err, &he) {
			return he
		}
		return httpx.NewError(409, 409, err.Error())
	}
	return nil
}

// Tests replace only the source stream. Production uses the image fetcher's
// dial and redirect checks and never passes a link to the node.
var openServerDisk = safeurl.Open

var errFileTransfer = errors.New("Could not read the entire disk or verify its format, size and checksum")
var errFileQuota = errors.New("The disks exceed the project quota")
var errFileTimeout = errors.New("The disk import timed out")

// Do not let the multipart writer finish a file on a premature EOF.
type diskBody struct{ io.LimitedReader }

func (b *diskBody) Read(p []byte) (int, error) {
	n, err := b.LimitedReader.Read(p)
	if err == io.EOF && b.N != 0 {
		err = io.ErrUnexpectedEOF
	}
	return n, err
}

// Both routes stream to the same untrusted import endpoint. Keep the provider
// lock through the PVE task and the receipt; never adopt a file after a crash.
func (h *Handler) transferDisk(ctx context.Context, m *Migration, j *durablejobs.Job, es *externalservice.ExternalService, ps *pve.Service, i int, body io.Reader, size int64) error {
	ctx, cancel := context.WithTimeout(ctx, min(pve.ImportTimeout, time.Until(m.CreatedAt.Add(fileServerLimit))))
	defer cancel()
	ctx, release, err := ps.LockImportUpload(ctx)
	if err != nil {
		return pve.ErrStagingBusy
	}
	defer release()
	d, f := &m.Disks[i], m.Customer.Files[i]
	store, filename, ok := strings.Cut(d.Source, ":import/")
	if !ok || store != es.PVEImportStorage() || !customerVolume.MatchString(d.Source) || d.Uploading ||
		filename != fmt.Sprintf("pc-customer-%s-%d.%s", m.ID, i, f.Format) {
		return errMigrationSource
	}
	fetch, end := context.WithCancelCause(ctx)
	defer end(nil)
	if j != nil {
		if _, err := ps.C.UploadSpace(ctx); pve.Unanswered(err) { // before a download that can take an hour
			return upstreamErr(computeBackend, err)
		}
		link, err := m.linkedDisk(h.fileKeys, j.Payload, i)
		if err != nil {
			return err
		}
		src, err := openServerDisk(fetch, link, importAlso(es.PVENetworkConfig().BlockedCIDRs))
		if err != nil {
			return errFileTransfer
		}
		defer src.Body.Close()
		body, size = newImportBody(src.Body, end), src.Size
		if size < 0 {
			limit := min(es.PVEImportUnknownSizeMaxGiB(), pve.MaxImportDiskGiB)
			if limit <= 0 {
				return errFileTransfer
			}
			tmp, n, err := spoolImage(body, int64(limit)<<30)
			if err != nil || tmp == nil {
				if errors.Is(context.Cause(fetch), errImportSourceSlow) {
					return errImportSourceSlow
				}
				return errFileTransfer
			}
			defer os.Remove(tmp.Name())
			defer tmp.Close()
			body, size = tmp, n
		}
	}
	if size <= 0 || size > pve.MaxImportDiskGiB<<30 {
		return errFileTransfer
	}
	// Nothing is on the store yet: without an answer the job can ask again.
	space, err := ps.C.UploadSpace(ctx)
	if pve.Unanswered(err) {
		return upstreamErr(computeBackend, err)
	}
	if err != nil || !pve.StorageHasRoom(space, size, es.PVEStorageHeadroomPct()) {
		return pve.ErrStorageFull
	}
	caps, err := ps.C.DetectStorage(ctx)
	if pve.Unanswered(err) {
		return upstreamErr(computeBackend, err)
	}
	if err != nil || !caps[store].HasContent("import") || !pve.StorageHasRoom(caps[store].Nodes[m.Node], size, es.PVEStorageHeadroomPct()) {
		return pve.ErrStorageFull
	}
	// A name on the store ahead of our upload is never ours to replace or remove.
	existing, err := ps.C.StorageContents(ctx, m.Node, store, "import", 0)
	if pve.Unanswered(err) {
		return upstreamErr(computeBackend, err)
	}
	if err != nil || slices.ContainsFunc(existing, func(r pve.StorageContent) bool { return r.VolID == d.Source }) {
		return errMigrationSource
	}
	// Fence this file before the first byte reaches Proxmox. Another upload
	// may have finished between this request's lookup and the provider lock.
	d.Uploading = true
	if err = h.saveFileDisk(ctx, m, j, es, 0); err != nil {
		d.Uploading = false
		return errFileTransfer
	}
	src := &diskBody{io.LimitedReader{R: body, N: size}}
	up, err := ps.C.UploadImportFile(fetch, m.Node, store, filename, src, size, f.Checksum, f.algorithm())
	if errors.Is(context.Cause(fetch), errImportSourceSlow) {
		return errImportSourceSlow
	}
	if err != nil || src.N != 0 || up == "" {
		return errFileTransfer
	}
	d.UploadTask = up
	if err = h.saveFileDisk(ctx, m, j, es, 0); err != nil || ps.C.WaitTask(ctx, up) != nil {
		return errFileTransfer
	}
	n, ctime, err := (importFiles{ps.C}).read(ctx, m.Node, d.Source)
	if err != nil {
		return errMigrationSource
	}
	d.Bytes, d.CTime, d.Uploading = n, ctime, false
	if m.State == "uploading" {
		m.State = "checking"
		for k, file := range m.Customer.Files {
			if file.UploadBytes > 0 && m.Disks[k].Bytes == 0 {
				m.State = "uploading"
				break
			}
		}
	}
	if err = h.saveFileDisk(ctx, m, j, es, n); err != nil {
		d.Bytes, d.Uploading = 0, true // No disk hold was admitted.
		if errors.Is(err, errFileQuota) {
			return errFileQuota
		}
		return errFileTransfer
	}
	return nil
}

func (h *Handler) saveFileDisk(ctx context.Context, m *Migration, j *durablejobs.Job, es *externalservice.ExternalService, n int64) error {
	db := h.migrations.DB()
	save := func(tc context.Context) error {
		if n > 0 {
			if err := db.LockXact(tc, pveQuotaLock(es.ID, m.ProjectID)); err != nil {
				return err
			}
			p, err := h.migrationProject(tc, m)
			if err != nil {
				return err
			}
			if he := h.enforcePVEQuota(tc, p, es, pveQuotaDemand{DiskGb: gibUp(n)}); he != nil {
				return errFileQuota
			}
		}
		var cur Migration
		ok, err := h.migrations.GetForUpdate(tc, m.ID, &cur)
		if err != nil {
			return err
		}
		if !ok || cur.Revision != m.Revision || cur.JobID != m.JobID {
			return errMigrationChanged
		}
		return h.writeMigration(tc, m)
	}
	if j != nil {
		return h.serverJobs.Checkpoint(ctx, j, save)
	}
	return db.WithTx(ctx, save)
}

// The repair command and final hardware must use exactly the same allocation.
// Commit the address and network plan together before letting a copy begin.
func (h *Handler) reserveFileNetwork(ctx context.Context, j *durablejobs.Job, m *Migration, stage *pve.Staging, es *externalservice.ExternalService, proj *Project) error {
	ctx, unlock, err := h.lockSDN(ctx, ctx, SDNRequestWait) // busy: the job comes back for it
	if err != nil {
		return err
	}
	defer unlock()
	pool, err := h.migrationNetwork(ctx, stage, es, proj, m.Target.NetworkID, m)
	if err != nil {
		return err
	}
	if reason, _, err := stage.Service.C.FirewallNotEnforcing(ctx); err != nil || reason != "" {
		return errEgressNotEnforcing().WithCause(err)
	}
	// As with a normal cloud-init drive, use the node's resolvers. The
	// repair CD only understands IPv4 and a guest cannot use a node's stub.
	dns, err := stage.Service.C.NodeDNS(ctx, m.Node)
	if err != nil {
		return err
	}
	dns = slices.DeleteFunc(dns, func(s string) bool {
		ip, err := netip.ParseAddr(s)
		return err != nil || !ip.Is4() || !ip.IsGlobalUnicast() || ip.As4()[0] >= 240
	})
	server := strconv.Itoa(m.VM.VMID)
	look, err := h.publicIPs.lookFirst(ctx, es.ID, pool.ID)
	if err != nil {
		return err
	}
	err = h.serverJobs.Checkpoint(look, j, func(tc context.Context) error {
		if err := h.migrations.DB().LockXact(tc, allocationLock(es.ID, server, privateNIC)); err != nil {
			return err
		}
		rows, err := h.publicIPs.ForServer(tc, es.ID, server)
		if err != nil {
			return err
		}
		if len(rows) > 0 {
			return errMigrationChanged
		}
		a, err := h.publicIPs.Allocate(tc, es.ID, proj.ID, server, privateNIC, *pool)
		if err != nil {
			return err
		}
		if err := m.setRepairNetwork(&MigrationNetwork{Address: a.IP, Prefix: a.Prefix, Gateway: pool.Gateway, DNS: dns}); err != nil {
			return err
		}
		m.Address = a
		return stage.Save(tc, stage.VM)
	})
	if err != nil {
		m.Address = nil
	}
	return err
}

// Only delete this job's generated names. An interrupted delete can already
// have succeeded. A replacement of a verified file is not ours to delete.
func (m *Migration) removeServerFiles(ctx context.Context, ps *pve.Service) error {
	if m.Customer.Cleaned {
		return nil
	}
	for i, d := range m.Disks {
		if d.Bytes == 0 && !d.Uploading {
			continue
		}
		if d.Uploading && d.UploadTask != "" {
			status, err := ps.C.TaskStatus(ctx, d.UploadTask)
			if err != nil || status.Status != "stopped" {
				return pve.ErrStagingRunning
			}
		}
		store, vol, _ := strings.Cut(d.Source, ":")
		if !migrationStore.MatchString(store) || vol != fmt.Sprintf("import/pc-customer-%s-%d.%s", m.ID, i, m.Customer.Files[i].Format) {
			return errMigrationSource
		}
		rows, err := ps.C.StorageContents(ctx, m.Node, store, "import", 0)
		if err != nil {
			return err
		}
		for _, r := range rows {
			if r.VolID != d.Source {
				continue
			}
			if d.CTime > 0 && int64(r.CTime) != d.CTime {
				return errMigrationSource
			}
			if err := ps.C.DeleteStorageVolume(ctx, m.Node, store, vol); err != nil {
				return err
			}
		}
	}
	m.Customer.Cleaned = true
	return nil
}

// Only the operator can resolve an unknown task or a cleanup conflict. Keep
// those instructions on the migration, not on the project row or audit event.
func (m *Migration) fileFault() string {
	if m.State == "attention" {
		return "The server could not be created. Please contact support."
	}
	return cmp.Or(m.Reason, serverCreateFailed)
}

func (h *Handler) failFileServer(ctx context.Context, m *Migration) error {
	row, err := h.cloud.FindByID(ctx, m.Customer.RowID)
	if err != nil {
		return err
	}
	if row != nil { // else the customer deleted it during the cleanup, and only the key is left
		if !row.PendingCreate() || row.ProjectID != m.ProjectID || row.ServiceID != m.ServiceID {
			return errMigrationChanged
		}
		data := pendingServerData(m.fileRequest(), "ERROR", m.fileFault())
		if m.State != "cancelled" {
			data["createUncertain"] = true
		}
		if _, err = h.cloud.SetPendingData(ctx, row, data, time.Now().UTC()); err != nil {
			return err
		}
	}
	if h.idempotency != nil {
		if m.State != "cancelled" {
			_, err = h.idempotency.SetFields(ctx, pgdoc.M{"jobId": m.JobID}, pgdoc.M{"state": idempotencyStateUncertain}, []string{"expiresAt"})
		} else {
			_, err = h.idempotency.DeleteMany(ctx, pgdoc.M{"jobId": m.JobID})
		}
	}
	return err
}

func (h *Handler) auditFileServer(ctx context.Context, m *Migration) {
	if m.Customer == nil {
		return
	}
	row, err := h.cloud.FindByID(ctx, m.Customer.RowID)
	if err != nil || row == nil {
		return
	}
	p, err := h.svc.GetProjectByID(ctx, m.ProjectID)
	if err != nil {
		return
	}
	fault := ""
	if m.State != "live" {
		fault = m.fileFault()
	}
	h.serverJobAudit(&pveServerBuild{JobID: m.JobID, Plan: pveServerPlan{By: m.Customer.By, ByName: m.Customer.ByName}}, p, row, fault)
}
