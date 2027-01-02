package pve

// imageimport.go — a customer image from a URL: the portal fetches it and streams it to the provider's import store
// (content=import), a VM takes it with import-from, and that VM becomes the project's template.
//
// A node never sees the tenant's URL. PVE's download-url follows redirects with no way to turn that off, and resolves the
// name again, so a server answering the portal with an image and the node with a 302 would reach the node's network. The
// portal's own fetch checks each address it dials (pkg/safeurl), and PVE gets nothing to fetch.
//
// PVE checks an uploaded image as untrusted and refuses a backing file, on upload and again on import-from. raw is not
// offered: no check can tell a disk image from any other bytes.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"mime/multipart"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// ImportTimeout bounds one import, from the first byte fetched to the template.
	ImportTimeout = time.Hour
	// MaxImportDiskGiB bounds an image's virtual size: a small qcow2 can claim a huge disk.
	MaxImportDiskGiB = 200 // ponytail: fixed limit, make it a provider setting if a site needs bigger images
)

// importSuffix makes the downloaded file's name unique (test seam).
var importSuffix = func() string { return randBase36(8) }

// ImportFormats are the formats an image import accepts.
var ImportFormats = map[string]bool{"qcow2": true, "vmdk": true}

// ImageImport is one import. Node has both stores active.
type ImageImport struct {
	Name, Format                string
	Source                      io.Reader // the image file, SourceSize bytes
	SourceSize                  int64
	Checksum, ChecksumAlgorithm string // optional, verified by PVE
	Node                        string
	ImportStorage, DiskStorage  string
	HeadroomPct                 float64
	// CheckDisk refuses a disk of this virtual size, which only the uploaded file can tell.
	CheckDisk func(ctx context.Context, sizeBytes int64) error
}

// LockImageImport allows one import at a time per project: each holds a portal connection and a node's temporary space
// for as long as it runs. The work runs under the context it returns, which ends when the lock is lost, and the release
// must be called. A process that dies frees the lock within its short lease. Busy = ConflictError.
func (s *Service) LockImageImport(ctx context.Context, projectID string) (context.Context, func(), error) {
	work, release, acquired, err := s.takeWorkLock(ctx, "pve-image-import-"+projectID, 0)
	if err != nil {
		return nil, nil, err
	}
	if !acquired {
		return nil, nil, conflictf("Another image import is running in this project. Try again when it has finished")
	}
	return work, release, nil
}

// importFilePrefix starts the name of every file an import uploads for the project.
func importFilePrefix(projectID string) string { return "pc-import-" + projectID + "-" }

// staleImportFile is the age past which no import can still use its file: the upload's task may write it for one
// ImportTimeout, the rest of the import takes another at most, and the margin covers the clocks of node and portal.
const staleImportFile = 2*ImportTimeout + 15*time.Minute

// ImportFile is a file on the import store, as one node lists it.
type ImportFile struct {
	node string
	StorageContent
}

// RemoveImportFiles deletes every file that imports of the project left on the import store: a process that died, an
// upload whose answer was lost, or a node that was down when the import wanted to remove its file. It is for the deletion
// of the project: nil means that none is left, and an import or upload at work, or a node whose store cannot be read, is
// an error. The sync takes only files older than any import (ImportFiles, RemoveOldImportFiles).
func (s *Service) RemoveImportFiles(ctx context.Context, projectID, store string) error {
	if projectID == "" || store == "" {
		return nil
	}
	ctx, release, err := s.LockImageImport(ctx, projectID)
	if err != nil {
		return err
	}
	defer release()
	if err := s.C.uploadsIdle(ctx); err != nil {
		return err
	}
	files, err := s.importFiles(ctx, store, true)
	return errors.Join(err, s.removeImportFiles(ctx, projectID, store, files, 0))
}

// ImportFiles lists the import store for RemoveOldImportFiles: one request for each node with a store of its own, one in
// all for a shared store. The files are those of every project, and of other portals that use the store. With an error it
// answers what it could read; a node where the store is not active is no error, its files wait for a later sync.
func (s *Service) ImportFiles(ctx context.Context, store string) ([]ImportFile, error) {
	if store == "" {
		return nil, nil
	}
	return s.importFiles(ctx, store, false)
}

// RemoveOldImportFiles deletes those of files (ImportFiles) that imports of the project left and no import can still use.
func (s *Service) RemoveOldImportFiles(ctx context.Context, projectID, store string, files []ImportFile) error {
	if projectID == "" || store == "" {
		return nil
	}
	return s.removeImportFiles(ctx, projectID, store, files, staleImportFile)
}

// importFiles lists the import store. With whole, a part of it that cannot be seen is an error.
func (s *Service) importFiles(ctx context.Context, store string, whole bool) ([]ImportFile, error) {
	caps, err := s.C.DetectStorage(ctx)
	if err != nil {
		return nil, err
	}
	st := caps[store]
	if !st.HasContent("import") {
		slog.Warn("pve image import: the import store is not in Proxmox or takes no import content, so files of cut imports on it cannot be looked for", "serviceId", s.ServiceID, "storage", store)
		return nil, nil
	}
	var out []ImportFile
	var problems []error
	read := false
	for _, node := range slices.Sorted(maps.Keys(st.Nodes)) {
		if st.Shared && read {
			break
		}
		if !st.Nodes[node].Active {
			if whole && !st.Shared {
				problems = append(problems, fmt.Errorf("import storage %s on node %s is not active, so uploaded images of the project may still be on it; bring it back, or remove the node from the cluster if it is lost", store, node))
			}
			continue
		}
		files, err := completeList[StorageContent](ctx, s.C, storageContentPath(node, store), url.Values{"content": {"import"}})
		if err != nil {
			problems = append(problems, fmt.Errorf("list import storage %s on node %s: %w", store, node, err))
			continue
		}
		read = true
		for _, f := range files {
			out = append(out, ImportFile{node, f})
		}
	}
	if whole && st.Shared && !read && len(problems) == 0 {
		problems = append(problems, fmt.Errorf("import storage %s is not active on any node, so uploaded images of the project may still be on it", store))
	}
	return out, errors.Join(problems...)
}

// removeImportFiles deletes those of files that an import of the project uploaded at least olderThan ago (0 = at any time).
func (s *Service) removeImportFiles(ctx context.Context, projectID, store string, files []ImportFile, olderThan time.Duration) error {
	name := regexp.MustCompile("^" + regexp.QuoteMeta(store+":import/"+importFilePrefix(projectID)) + `[0-9a-z]+\.(qcow2|vmdk)$`)
	var problems []error
	for _, f := range files {
		if !name.MatchString(f.VolID) || olderThan > 0 && (f.CTime <= 0 || time.Since(time.Unix(int64(f.CTime), 0)) < olderThan) {
			continue
		}
		if err := s.C.DeleteStorageVolume(ctx, f.node, store, strings.TrimPrefix(f.VolID, store+":")); err != nil {
			problems = append(problems, fmt.Errorf("delete %s on node %s (the API token needs Datastore.Allocate on the storage): %w", f.VolID, f.node, err))
			continue
		}
		slog.Warn("pve image import: removed the file of an import that was cut", "project", projectID, "node", f.node, "volume", f.VolID)
	}
	return errors.Join(problems...)
}

// uploadsIdle refuses while a node still copies an upload of the portal's token: the file of an import that was cut can be
// in it, and the task does not say so. The token sees its own tasks without Sys.Audit.
func (c *Client) uploadsIdle(ctx context.Context) error {
	nodes, err := c.AllNodes(ctx)
	if err != nil {
		return err
	}
	for _, n := range nodes {
		if n.Status != "online" {
			continue // nothing runs there
		}
		tasks, err := c.nodeTasks(ctx, n.Node, formVals{"source": "active", "typefilter": "imgcopy"})
		if err != nil {
			return fmt.Errorf("read the uploads that run on node %s: %w", n.Node, err)
		}
		if slices.ContainsFunc(tasks, func(t NodeTask) bool { return t.EndTime == 0 }) {
			return fmt.Errorf("an upload is running on node %s, which may be an image of the project", n.Node)
		}
	}
	return nil
}

// LockImportUpload allows one upload at a time per provider: pveproxy spools a body to the API node's root disk before PVE
// sees it, so uploads of several projects could each pass the room check and together fill that disk.
// ponytail: per provider, not per API node, because a provider has one API address in use at a time. One large upload holds
// up every other project's for as long as it takes (409 meanwhile); a byte budget on the disk would let small ones through.
func (s *Service) LockImportUpload(ctx context.Context) (context.Context, func(), error) {
	work, release, err := s.takeImportUpload(ctx)
	if err != nil {
		return nil, nil, err
	}
	if s.UploadHold != nil {
		if err := s.UploadHold(work); err != nil {
			release()
			return nil, nil, conflictf("Cannot exclude an unfinished customer ISO copy on this provider")
		}
	}
	return work, release, nil
}

func (s *Service) takeImportUpload(ctx context.Context) (context.Context, func(), error) {
	work, release, acquired, err := s.takeWorkLock(ctx, "pve-image-upload-"+s.ServiceID, 0)
	if err != nil {
		return nil, nil, err
	}
	if !acquired {
		return nil, nil, conflictf("Another image is being uploaded on this provider. Try again in a few minutes")
	}
	return work, release, nil
}

// UploadImportFile streams an image into storage's import directory (POST .../upload, multipart) and returns the task
// that checks and copies it. Needs Datastore.AllocateTemplate on the storage. PVE refuses an upload with no
// Content-Length, so size must be exact. A client of its own: the shared timeout would bound the whole body (ctx bounds
// this), and a connection reused from an earlier call can be closed under a body that cannot be sent again.
func (c *Client) UploadImportFile(ctx context.Context, node, storage, filename string, src io.Reader, size int64, checksum, algorithm string) (UPID, error) {
	if err := c.refuseClosed(ctx, node); err != nil {
		return "", err
	}
	return c.uploadSizedFile(ctx, node, storage, filename, "import", src, size, checksum, algorithm)
}

func (c *Client) uploadSizedFile(ctx context.Context, node, storage, filename, kind string, src io.Reader, size int64, checksum, algorithm string) (UPID, error) {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	fields := [][2]string{{"content", kind}}
	if checksum != "" {
		// pveproxy's parser wants these in this order: content, checksum-algorithm, checksum, the file (400 otherwise).
		fields = append(fields, [2]string{"checksum-algorithm", algorithm}, [2]string{"checksum", checksum})
	}
	for _, f := range fields {
		if err := w.WriteField(f[0], f[1]); err != nil {
			return "", err
		}
	}
	if _, err := w.CreateFormFile("filename", filename); err != nil {
		return "", err
	}
	head := bytes.Clone(buf.Bytes())
	buf.Reset()
	if err := w.Close(); err != nil {
		return "", err
	}
	path := "/nodes/" + url.PathEscape(node) + "/storage/" + url.PathEscape(storage) + "/upload"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL()+path, io.MultiReader(bytes.NewReader(head), src, &buf))
	if err != nil {
		return "", err
	}
	req.ContentLength = int64(len(head)) + size + int64(buf.Len())
	t := c.http.Transport.(*http.Transport).Clone()
	t.DisableKeepAlives = true
	defer t.CloseIdleConnections()
	var upid UPID
	if err := c.sendBody(&http.Client{Transport: t, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse // the upload URL stays on its configured PVE endpoint
	}}, req, w.FormDataContentType(), &upid); err != nil {
		return "", err
	}
	return upid, nil
}

// uploadSpace is the room for an upload on the API node: pveproxy spools the body to /var/tmp there before PVE sees it,
// whichever node it is for, and that is the node's root disk on a stock install.
func (c *Client) uploadSpace(ctx context.Context) (StorageNodeState, error) {
	var rows []struct {
		Type  string `json:"type"`
		Name  string `json:"name"`
		Local int    `json:"local"`
	}
	if err := c.get(ctx, "/cluster/status", nil, &rows); err != nil {
		return StorageNodeState{}, err
	}
	for _, r := range rows {
		if r.Type == "node" && r.Local == 1 {
			var st struct {
				RootFS struct {
					Total int64 `json:"total"`
					Avail int64 `json:"avail"`
				} `json:"rootfs"`
			}
			if err := c.get(ctx, "/nodes/"+url.PathEscape(r.Name)+"/status", nil, &st); err != nil {
				return StorageNodeState{}, err
			}
			return StorageNodeState{Active: true, Total: st.RootFS.Total, Avail: st.RootFS.Avail}, nil
		}
	}
	return StorageNodeState{}, fmt.Errorf("pve: the API node is not in the cluster status")
}

// VolumeSizeBytes reads a volume's virtual size.
func (c *Client) VolumeSizeBytes(ctx context.Context, node, storage, volid string) (int64, error) {
	var out struct {
		Size int64 `json:"size"`
	}
	path := "/nodes/" + node + "/storage/" + url.PathEscape(storage) + "/content/" + url.PathEscape(volid)
	if err := c.get(ctx, path, nil, &out); err != nil {
		return 0, err
	}
	return out.Size, nil
}

// countReader says how much of a source was read.
type countReader struct {
	r io.Reader
	n atomic.Int64 // the transport can still read while the call that started it has returned
}

func (c *countReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n.Add(int64(n))
	return n, err
}

// ImportImage runs an import to a template in the project's pool and returns its vmid and disk size. Whatever fails,
// no VM is left, and neither is the uploaded file while the token may delete it. What a process that dies here leaves,
// RemoveStaleBuilds (the VM) and RemoveOldImportFiles (the file) take.
func (s *Service) ImportImage(ctx context.Context, projectID string, req ImageImport) (int, int64, error) {
	ctx, cancel := context.WithTimeout(ctx, ImportTimeout)
	defer cancel()
	upload, releaseUpload, err := s.LockImportUpload(ctx)
	if err != nil {
		return 0, 0, err
	}
	releaseUpload = sync.OnceFunc(releaseUpload)
	defer releaseUpload()
	space, err := s.C.uploadSpace(upload)
	if err != nil {
		if IsForbidden(err) {
			return 0, 0, conflictf("The provider's API token cannot read the node's disk space (it needs Sys.Audit on /nodes)")
		}
		return 0, 0, err
	}
	if !StorageHasRoom(space, req.SourceSize, req.HeadroomPct) {
		slog.Warn("pve image import: the API node has no room for the upload", "project", projectID, "bytes", req.SourceSize, "avail", space.Avail)
		return 0, 0, conflictf("This image is too large to upload right now. Try again later, or use a smaller image")
	}
	file := importFilePrefix(projectID) + importSuffix() + "." + req.Format
	volid := req.ImportStorage + ":import/" + file
	source := &countReader{r: req.Source}
	stored := true // the node can hold the file
	defer func() {
		if stored {
			s.dropImportFile(ctx, req.Node, volid)
		}
	}()
	up, err := s.C.UploadImportFile(upload, req.Node, req.ImportStorage, file, source, req.SourceSize, req.Checksum, req.ChecksumAlgorithm)
	if err != nil {
		// Without the whole body, or with a refusal, the node has nothing. Otherwise only its answer was lost.
		stored = source.n.Load() == req.SourceSize && !taskRefused(err)
		if IsForbidden(err) {
			return 0, 0, conflictf("The provider's API token cannot import images (it needs Datastore.AllocateTemplate on storage %s)", req.ImportStorage)
		}
		return 0, 0, err
	}
	// The node has the body now and works on it whatever happens to this call. So the wait outlives ctx, or the file would
	// land after everything here had given up on it, with the project's lock released and nothing to remove it.
	if !s.C.TaskStopped(ctx, up, ImportTimeout) {
		return 0, 0, fmt.Errorf("pve image import: upload task %s: no answer from the node", up)
	}
	st, err := s.C.TaskStatus(context.WithoutCancel(ctx), up)
	if err != nil {
		return 0, 0, err
	}
	if !TaskOK(st.ExitStatus) {
		stored = false // the node keeps no file of an upload it refused
		slog.Warn("pve image import: upload", "project", projectID, "err", st.ExitStatus)
		return 0, 0, conflictf("The image is not a valid %s file, or does not match its checksum (a backing file is not allowed)", req.Format)
	}
	if err := upload.Err(); err != nil {
		return 0, 0, err
	}
	releaseUpload() // it is off the API node's disk

	size, err := s.C.VolumeSizeBytes(ctx, req.Node, req.ImportStorage, volid)
	if err != nil {
		return 0, 0, err
	}
	if size > MaxImportDiskGiB<<30 {
		return 0, 0, conflictf("The image's disk is %d GiB; the limit is %d GiB", size>>30, MaxImportDiskGiB)
	}
	if req.CheckDisk != nil {
		if err := req.CheckDisk(ctx, size); err != nil {
			return 0, 0, err
		}
	}
	// Empty first: the disk and CD need a VM already in the pool. Named from the start, or the sampler bills the
	// VM as a server for as long as import-from runs (the config, name included, lands when the task ends).
	o, made := CloneOpts{Name: newImportBuildName(nowUTC()), Pool: s.PoolFor(projectID), Storage: req.DiskStorage}, false
	lost := make(map[int]bool)
	err = PastLeftVolumes(ctx, s.C, req.Node, 0, func() (CloneOpts, error) {
		id, _, err := s.takeVMIDRetry(ctx, o, lost, func(ctx context.Context, id int) (UPID, error) {
			return s.C.CreateVM(ctx, req.Node, map[string]string{"vmid": strconv.Itoa(id), "pool": o.Pool, "name": o.Name})
		})
		o.NewID, made = id, err == nil
		if err != nil {
			return o, err
		}
		// The same shape as a pipeline template (images/build.py), without the NIC: every server gets its own on create.
		up, err := s.C.SetVMConfig(ctx, req.Node, id, map[string]string{
			"ostype": "l26", "cores": "2", "memory": "2048", "cpu": "host", "agent": "1",
			"scsihw": "virtio-scsi-single", "serial0": "socket", "vga": "std", "tags": TagManaged, "boot": "order=scsi0",
			"scsi0": fmt.Sprintf("%s:0,discard=on,import-from=%s", req.DiskStorage, volid),
			"ide2":  req.DiskStorage + ":cloudinit",
		})
		if err == nil {
			err = s.C.WaitTask(ctx, up)
		}
		if err != nil {
			err = s.undoBuild(ctx, req.Node, id, o.Name, "", err)
		}
		return o, err
	})
	vmid := o.NewID
	if err != nil && made {
		// A VM that is not known to be gone is in err (VMLeftError): no sync sees it, so the log is where the operator does.
		slog.Warn("pve image import: import-from", "project", projectID, "vmid", vmid, "node", req.Node, "err", err)
		if LeftVolume(err, vmid) != "" {
			return 0, 0, conflictf("The image could not be imported. Your file is not the cause. Import it again; if it fails again, contact support")
		}
		return 0, 0, conflictf("The image could not be imported: it is not a valid %s disk, or storage %s refused it", req.Format, req.DiskStorage)
	}
	if err != nil {
		return 0, 0, err
	}
	fail := func(err error) (int, int64, error) {
		s.destroyBestEffort(context.WithoutCancel(ctx), req.Node, vmid)
		return 0, 0, err
	}
	if up, err = s.C.ToTemplate(ctx, req.Node, vmid); err == nil {
		err = s.C.WaitTask(ctx, up)
	}
	if err != nil {
		return fail(err)
	}
	if up, err = s.C.SetVMConfig(ctx, req.Node, vmid, map[string]string{"name": req.Name}); err == nil {
		err = s.C.WaitTask(ctx, up)
	}
	if err != nil {
		return fail(err)
	}
	return vmid, size, nil
}

// dropImportFile removes the uploaded file. It needs Datastore.Allocate on the import store, which the role does
// not hold anywhere else (docs/proxmox-permissions.md); without it the image still works, the file stays, and Test
// connection warns. A file that could not be removed is the next syncs' (RemoveOldImportFiles).
func (s *Service) dropImportFile(ctx context.Context, node, volid string) {
	ctx = context.WithoutCancel(ctx)
	store, vol := slotStorage(volid), volid[len(slotStorage(volid))+1:]
	if err := s.C.DeleteStorageVolume(ctx, node, store, vol); err != nil {
		slog.Error("pve image import: could not remove the uploaded file; if it stays on the store, a later sync of the project tries again (the API token needs Datastore.Allocate there)", "volume", volid, "err", err)
	}
}
