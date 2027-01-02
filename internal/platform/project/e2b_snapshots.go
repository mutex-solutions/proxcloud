package project

// e2b_snapshots.go — pause, resume, snapshots and fork of a sandbox's filesystem (SB7, docs/managed-sandbox.md §8).
// Ported from the earlier implementation (EE).
//
// A snapshot is a template (as in E2B: Sandbox.create(snapshotID), DELETE /templates/{id}):
//  1. `sandbox-init -snapshot` in the sandbox streams a gzip tar of everything changed since boot; the portal streams
//     it into the provider's build bucket (one PUT up to 16 MiB, else multipart, UNSIGNED-PAYLOAD);
//  2. a pod in sbx-build fetches it with a presigned GET and `crane append`s it as one layer onto the sandbox's image,
//     pushing <templateRegistry>/<project>/<template>:<build> with the project's build account.
//
// Pause = snapshot + save the sandbox's CR (tokens, env, metadata, network), answered once the capture is stored; the
// sandbox shows as paused but runs (and bills) until its image is pushed, then it is deleted (finishPause). Resume (POST
// /sandboxes/{id}/resume, connect to a paused sandbox, or the wake endpoint for autoResume) recreates it under the
// same id from the snapshot image. Processes, memory and open connections are not kept (E2B's mode "filesystem"); a
// request for memory (memory: true, autoPauseMemory: true) is refused with 400, never served as a filesystem pause.
// Fork = snapshot + up to 10 clones with new ids and new tokens. autoPause pauses at the timeout (job
// sandboxAutoPause). A stored snapshot is billed per GB-hour (SANDBOX_SNAPSHOT) until it is resumed or deleted.

import (
	"archive/tar"
	"cmp"
	"compress/gzip"
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

const (
	snapshotWait = 15 * time.Minute // how long a background assembly is followed
	maxForkCount = 10
	// maxSnapshotBytes is what a snapshot's layer may unpack to on the machine that starts a sandbox from it, where no
	// pod's disk limit counts it. Twice a sandbox's disk: what a sandbox within its limit holds always fits, with the
	// archive's headers and the files it keeps in memory.
	maxSnapshotBytes = int64(2*sandbox.DiskLimitGiB) << 30
	// autoPauseParallel: pauses the job runs at once (each holds a capture stream and an assembly pod).
	autoPauseParallel = 4

	pausedPausing    = "pausing"  // the capture is stored, its image is being assembled: the sandbox still runs
	pausedStopping   = "stopping" // the image is ready, the sandbox is being deleted
	pausedResuming   = "resuming"
	pausedDiscarding = "discarding" // a delete must finish snapshot cleanup; never resume or replace it
	// pauseLease: a pause's driver (finishPause) renews its lease every pauseRenew; one left to lapse is a stopped
	// portal's, and the autoPause tick takes the pause over (redrivePauses).
	pauseLease = 2 * time.Minute
	pauseRenew = 30 * time.Second
	// pauseHold: how long past its start a pause keeps its sandbox from its end: the image wait, then the delete.
	pauseHold = snapshotWait + 10*time.Minute
	// pauseRetryEnd: the least a failed pause leaves its sandbox to run, so an autoPause one past its end is not
	// removed at once but paused again by the next tick.
	pauseRetryEnd = 5 * time.Minute
	resumeLease   = snapshotWait + time.Duration(sandbox.MaxStartupSeconds)*time.Second + 2*time.Minute // covers waiting for a snapshot still being assembled
)

// The E2B SDK gives up on a request after 120 s (request_timeout 60 s, taken as read + write by its transport), and a
// request it left is lost work. These bound what a request waits for; vars so the integration tests can shorten them.
var (
	// PauseJoinWait: how long a connect, resume or wake waits for a pause whose image is still being assembled before
	// it cancels that pause and answers with the sandbox, which still runs and holds every file.
	PauseJoinWait = 45 * time.Second
	// SnapshotRequestWait: how long after it arrived a fork or a create from a snapshot waits for the snapshot image;
	// past it a create can use the previous default, or answers 503 (retry) if no image is ready.
	SnapshotRequestWait = 60 * time.Second
	// ForkReuseWindow: how long after a fork arrived its snapshot serves a retry of that fork (the same sandbox in the
	// same project) instead of a new capture, so a client retrying the 503 gets its forks once the image is ready on a
	// site where the assembly takes longer than SnapshotRequestWait. Job sandboxBuildSync drops one left unused.
	ForkReuseWindow = 5 * time.Minute
)

// SetSandboxPaused wires the sandbox_paused collection (nil = pause and resume off).
func (h *Handler) SetSandboxPaused(s *pgdoc.Store) { h.sbPaused = s }

// pausedSandbox is a paused sandbox: its saved CR and the snapshot template it resumes from. Keyed by the sandbox id.
type pausedSandbox struct {
	ID         string         `json:"id"`
	ProjectID  string         `json:"projectId"`
	ServiceID  string         `json:"serviceId"`
	TemplateID string         `json:"templateId"` // the internal snapshot template
	Saved      map[string]any `json:"saved"`      // the CR as it was (sandbox.SavedSandbox)
	PausedAt   *time.Time     `json:"pausedAt"`
	// State is "" once paused, "pausing" while its image is assembled (the sandbox runs), "stopping" while the sandbox
	// is deleted, "resuming" while a resume brings it back, and "discarding" until snapshot cleanup succeeds.
	// LeaseUntil bounds a transition: an expired one is a crashed caller's, and the record counts as paused again (or,
	// for a pause, as never paused).
	State           string     `json:"state,omitempty"`
	LeaseUntil      *time.Time `json:"leaseUntil,omitempty"`
	ResumeUncertain bool       `json:"resumeUncertain,omitempty"`
	// Automatic pauses must reauthorize source deletion after the asynchronous
	// image assembly, including after a portal restart/redrive.
	AbuseGuard *abusePauseGuard `json:"abuseGuard,omitempty"`
}

// e2bStatusErr is an error with the HTTP status the E2B API answers it with (e2bError reads it).
type e2bStatusErr struct {
	code int
	msg  string
}

func (e e2bStatusErr) Error() string { return e.msg }

var (
	errSandboxBusy      = e2bStatusErr{http.StatusConflict, "the sandbox is busy with another command, a pause or a resume; retry in a few seconds"}
	errAlreadyRunning   = e2bStatusErr{http.StatusConflict, "the sandbox is already running"}
	errAlreadyPaused    = e2bStatusErr{http.StatusConflict, "the sandbox is already paused"}
	errMemorySnapshot   = e2bStatusErr{http.StatusBadRequest, "memory snapshots (mode \"full\") are not supported: pause or snapshot with mode \"filesystem\"; running processes are not kept"}
	errSnapshotNotReady = e2bStatusErr{http.StatusServiceUnavailable, "the snapshot is still being assembled; retry in a few seconds"}
	errSnapshotGone     = errors.New("snapshot not found")
	errSnapshotTooLarge = e2bStatusErr{http.StatusBadRequest, fmt.Sprintf("the files changed in this sandbox are larger than the %d GiB a snapshot may unpack to "+
		"(a sparse file counts with its full size); delete files and try again", maxSnapshotBytes>>30)}
)

func (p *pausedSandbox) leased(now time.Time) bool {
	return p.State != "" && p.LeaseUntil != nil && now.Before(*p.LeaseUntil)
}

// Named snapshots use the build bucket and builder to assemble the captured layer.
func (h *Handler) snapshotReason(c *e2bCaller) *templateReason {
	if c.ss != nil && c.ss.Config().Import.Managed {
		return &templateReason{"managed_snapshot_off", "Named snapshots are not available on managed sandbox workers."}
	}
	if reason := h.buildReason(context.Background(), c); reason != nil {
		return reason
	}
	if !buildStorageConfigured(c.ss.Config().BuildStorage) {
		return buildStorageMissing
	}
	if !h.snapshotsAvailable(c.ss.Config()) {
		return &templateReason{"snapshot_store", "Snapshot storage is not configured at this location."}
	}
	return nil
}

func (h *Handler) snapshotsOn(c *e2bCaller) error {
	if reason := h.snapshotReason(c); reason != nil {
		// A location without snapshots stays one: 403, since a client retries a 503. Only a switched off provider may return.
		status := http.StatusForbidden
		if reason.Code == "provider_disabled" {
			status = http.StatusServiceUnavailable
		}
		return e2bStatusErr{status, reason.Message}
	}
	return nil
}

func (h *Handler) snapshotsAvailable(cfg sandbox.Config) bool {
	return h.sbTemplates != nil && h.sbPaused != nil && buildsOn(cfg)
}

// savedLifecycleAdmission is intentionally independent of snapshot capture/export.
// Current snapshots always produce managed images; no legacy marker enables restore.
func savedLifecycleAdmission(cfg sandbox.Config) error {
	if !sandbox.SavedLifecycleAvailable(cfg) {
		return sandbox.ErrManagedSavedStartHeld
	}
	return nil
}

// savedLifecycleSourceScope preserves own-resource 404 before capability refusal.
// It is a read-only scoped DB lookup, never a cluster probe, claim or capture.
func (h *Handler) savedLifecycleSourceScope(ctx context.Context, c *e2bCaller, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !sandbox.ValidID(id) {
		return sandbox.ErrNotFound
	}
	if h.callerPaused(ctx, c, id) != nil {
		return nil
	}
	row := h.e2bRow(ctx, c, id)
	if row == nil || row.Data["status"] == sandbox.StatusDeleted {
		return sandbox.ErrNotFound
	}
	return nil
}

// updatePaused changes the paused record under a row lock. fn returns an error to abort (nothing is written); remove
// asks for the record to be deleted.
func (h *Handler) updatePaused(ctx context.Context, projectID, id string, fn func(p *pausedSandbox) (remove bool, err error)) error {
	return h.sbPaused.DB().WithTx(context.WithoutCancel(ctx), func(tc context.Context) error {
		if err := h.lockPaused(tc, id); err != nil {
			return err
		}
		var p pausedSandbox
		found, err := h.sbPaused.GetForUpdate(tc, id, &p)
		if err != nil {
			return err
		}
		if !found || p.ProjectID != projectID {
			return sandbox.ErrNotFound
		}
		remove, err := fn(&p)
		if err != nil {
			return err
		}
		if remove {
			_, err = h.sbPaused.DeleteByID(tc, id)
			return err
		}
		return h.sbPaused.Upsert(tc, id, &p)
	})
}

// lockPaused serialises every transition of one sandbox id, also before its record exists.
func pausedLockKey(id string) string { return "sandbox_paused:" + id }

func (h *Handler) lockPaused(tc context.Context, id string) error {
	return h.sbPaused.DB().LockXact(tc, pausedLockKey(id))
}

// waitGone waits until the sandbox's CR is gone (a pause or a kill deleting it), so a resume never starts while the
// old pod still holds the id.
func waitGone(ctx context.Context, c *e2bCaller, id string, limit time.Duration) bool {
	deadline := time.Now().Add(limit)
	for {
		if _, err := c.ss.GetSandbox(ctx, c.proj.ID, id); errors.Is(err, sandbox.ErrNotFound) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(time.Second):
		}
	}
}

// memoryFlag reads E2B's optional {memory, name} body. Absent or false = filesystem; true = 400.
func memoryFlag(w http.ResponseWriter, r *http.Request) (name string, ok bool) {
	var b struct {
		Memory *bool  `json:"memory"`
		Name   string `json:"name"`
	}
	if !decodeE2B(w, r, &b) {
		return "", false
	}
	if b.Memory != nil && *b.Memory {
		e2bErr(w, errMemorySnapshot.code, errMemorySnapshot.msg)
		return "", false
	}
	return b.Name, true
}

// ---- snapshots -------------------------------------------------------------------------------------------------

// snapshotSandbox captures the sandbox's filesystem changes and starts assembling the snapshot image, returning the
// snapshot template with its build still "building". The capture (exec + upload, seconds) happens in the request; the
// assembly (a pod running crane append, tens of seconds) finishes in the background, so create_snapshot answers fast
// and survives the client going away; a pause waits for it before deleting the sandbox. awaitSnapshot waits for (or
// completes) it.
// internal = a pause's or fork's snapshot (hidden from GET /snapshots and /templates); forkUntil: a fork's, reused by a
// retry of that fork until then.
func (h *Handler) snapshotSandbox(ctx context.Context, c *e2bCaller, id, name string, internal bool, forkUntil *time.Time) (out *sandboxTemplateDoc, err error) {
	if h.sbSafety == nil || ctx.Value(captureLockKey{}) == id {
		return h.snapshotSandboxWork(ctx, c, id, name, internal, forkUntil)
	}
	err = h.underCaptureLock(ctx, c.es.ID, c.proj.ID, id, captureLockWait, func(ctx context.Context) error {
		var e error
		out, e = h.snapshotSandboxWork(ctx, c, id, name, internal, forkUntil)
		return e
	})
	return
}
func (h *Handler) snapshotSandboxWork(ctx context.Context, c *e2bCaller, id, name string, internal bool, forkUntil *time.Time) (*sandboxTemplateDoc, error) {
	if err := h.snapshotsOn(c); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, snapshotWait)
	defer cancel()
	saved, err := c.ss.SavedSandbox(ctx, c.proj.ID, id)
	if err != nil {
		return nil, err
	}
	cfg := c.ss.Config()
	tm := sandbox.TemplateOfSaved(saved)
	active, err := c.ss.ActiveBuildWorkers(ctx, c.proj.ID)
	if err != nil {
		return nil, err
	}
	t, bl, created, err := h.reserveSnapshot(ctx, c, id, name, internal, forkUntil, tm, sandbox.ImageOfSaved(saved), active)
	if err != nil {
		return nil, err
	}

	bs, err := buildStorage(cfg)
	if err != nil {
		return nil, err
	}
	buildID := bl.BuildID
	key := contextKey(t.ProjectID, t.ID, snapshotHash(buildID))
	undo := func(cause error) (*sandboxTemplateDoc, error) {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second) // ctx may be what ended the capture
		defer cancel()
		h.dropLayer(ctx, cfg, t.ProjectID, t.ID, buildID)
		h.failSnapshot(ctx, t.ProjectID, t.ID, buildID, cause)
		if created { // a layer the bucket did not delete keeps the record, for the job to go on
			if err := h.deleteTemplate(ctx, c.ss, t); err != nil {
				slog.Warn("e2b: delete a failed snapshot", "template", t.ID, "err", err)
			}
		}
		return nil, cause
	}

	// 1. Stream the filesystem changes into the bucket (the size is not known up front).
	t0 := time.Now()
	// The archive is read and counted as it is uploaded: a capture that is not a whole gzip tar fails here, before an
	// assembly is started (seen on the lab: a 191 MB layer crane could not read, "unexpected EOF"). The count is the
	// billed size.
	pr, pw := io.Pipe()
	go func() { pw.CloseWithError(c.ss.SnapshotFS(ctx, c.proj.ID, id, pw)) }()
	vr, vw := io.Pipe()
	type checkResult struct {
		size int64
		err  error
	}
	checked := make(chan checkResult, 1)
	go func() {
		n, err := checkLayer(vr, maxSnapshotBytes)
		_ = vr.CloseWithError(err) // unblocks the upload if the check stops reading early
		checked <- checkResult{n, err}
	}()
	err = bs.put(ctx, key, io.TeeReader(pr, vw))
	vw.CloseWithError(err)
	res := <-checked
	if errors.Is(res.err, errSnapshotTooLarge) {
		_ = pr.CloseWithError(res.err)
		return undo(errSnapshotTooLarge)
	}
	if err == nil && res.err != nil {
		err = fmt.Errorf("the capture is not a complete archive: %w", res.err)
	}
	if err != nil {
		_ = pr.CloseWithError(err)
		return undo(fmt.Errorf("snapshot upload: %w", err))
	}
	size := res.size
	slog.Info("e2b: snapshot captured", "sandbox", id, "template", t.ID, "bytes", size, "took", time.Since(t0))
	layerURL, err := bs.fetchURL(ctx, key)
	if err != nil {
		return undo(err)
	}

	// 2. Record the build, then append the layer onto the sandbox's image in the background.
	cur, err := h.loadTemplate(ctx, c.templates(), t.ID)
	if err != nil || cur == nil {
		return undo(fmt.Errorf("snapshot record: %v", err))
	}
	t = cur
	reserved := t.build(buildID)
	if reserved == nil {
		return undo(errBuildPinState)
	}
	reserved.SizeBytes = size
	if err := h.saveTemplate(ctx, t); err != nil {
		return undo(err)
	}
	err = h.withSandboxStart(ctx, c.es.ID, func(tc context.Context) error {
		return c.ss.StartSnapshot(tc, sandbox.SnapshotRequest{
			ProjectID: t.ProjectID, TemplateID: t.ID, BuildID: buildID, Base: bl.From,
			Image: templateImage(cfg, t, buildID), LayerURL: layerURL,
		})
	})
	if err != nil {
		return undo(err)
	}
	go func() {
		bctx, cancel := context.WithTimeout(context.Background(), snapshotWait)
		defer cancel()
		if _, err := h.awaitSnapshot(bctx, c, t.ID, buildID); err != nil && !errors.Is(err, errSnapshotGone) { // gone: deleted meanwhile
			slog.Error("e2b: snapshot assembly", "template", t.ID, "err", err)
		}
	}()
	return t, nil
}

// reserveSnapshot serializes absent names with imports, aliases and v3 reservations.
// Admission/identity are durable before capture starts; this transaction never
// performs filesystem, object-store or cluster I/O.
func (h *Handler) reserveSnapshot(ctx context.Context, c *e2bCaller, id, name string, internal bool, forkUntil *time.Time, tm sandbox.Template, image string, active map[string]bool) (*sandboxTemplateDoc, templateBuild, bool, error) {
	if err := h.sbTemplates.Ensure(ctx); err != nil {
		return nil, templateBuild{}, false, err
	}
	var out *sandboxTemplateDoc
	var build templateBuild
	created := false
	err := h.sbTemplates.DB().WithTx(ctx, func(tc context.Context) error {
		if err := h.sbTemplates.DB().LockXact(tc, projectTemplateLock(c.proj.ID)); err != nil {
			return err
		}
		if name == "" {
			name = "snapshot-" + strings.TrimPrefix(id, "sbx-") + "-" + newToken(3)
		}
		if !templateTagRe.MatchString(name) {
			return e2bStatusErr{http.StatusBadRequest, "invalid snapshot name"}
		}
		if _, ok := c.ss.Config().Templates[name]; ok {
			return e2bStatusErr{http.StatusConflict, "snapshot name identifies a built-in template"}
		}
		current, err := h.loadTemplate(tc, c.templates(), name)
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		if current != nil {
			var locked sandboxTemplateDoc
			found, err := h.sbTemplates.GetForUpdate(tc, current.ID, &locked)
			if err != nil {
				return err
			}
			if !found {
				return sandbox.ErrNotFound
			}
			current = &locked
			if current.Deleting || current.Kind != "snapshot" || current.Internal != internal || current.Name != name {
				return e2bStatusErr{http.StatusConflict, "snapshot name identifies a different template"}
			}
			for _, b := range current.Builds {
				if b.Import != nil || !buildTerminal(&b) || buildPinActive(b) {
					return errBuildPinState
				}
			}
		} else {
			count, err := h.sbTemplates.Count(tc, c.visibleTemplates())
			if err != nil {
				return err
			}
			if !internal && count >= maxTemplatesPerProject {
				return sandbox.ErrQuotaExceeded
			}
			current = &sandboxTemplateDoc{ID: newTemplateID(), ProjectID: c.proj.ID, ServiceID: c.es.ID, Name: name, Tags: map[string]string{}, CreatedAt: &now, Kind: "snapshot", Internal: internal, SourceSandbox: id, ForkUntil: forkUntil,
				CPU: tm.CPU, MemoryGiB: tm.MemoryGiB, GPU: tm.GPU}
			created = true
		}
		// A layer the bucket did not delete yet still takes room there: it counts beside the running builds.
		var all []sandboxTemplateDoc
		if err := h.sbTemplates.Find(tc, c.templates(), &all); err != nil {
			return err
		}
		taken := maps.Clone(active)
		for _, t := range all {
			for _, id := range t.StagedLayers {
				taken[id] = true
			}
		}
		if err := h.workerAdmission(tc, c, "", taken); err != nil {
			return err
		}
		build = templateBuild{BuildID: uuid.NewString(), Status: sandbox.BuildBuilding, StartCmd: tm.StartCmd, ReadyCmd: tm.ReadyCmd, StartAsRoot: tm.StartAsRoot, User: tm.User, Workdir: tm.Workdir, From: image, Tags: []string{"default"}, CreatedAt: &now,
			Size: &snapshotSize{CPU: tm.CPU, MemoryGiB: tm.MemoryGiB, GPU: tm.GPU}}
		current.Builds = append(current.Builds, build)
		current.StagedLayers = append(current.StagedLayers, build.BuildID)
		current.UpdatedAt = &now
		if err := h.sbTemplates.Upsert(tc, current.ID, current); err != nil {
			return err
		}
		out = current
		return nil
	})
	return out, build, created, err
}

func snapshotHash(buildID string) string { return "snapshot-" + buildID }

var errSnapshotCapturing = e2bStatusErr{http.StatusConflict, "the snapshot is still being taken; delete it again in a few moments"}

// Both the upload and StartSnapshot run under the same capture deadline. Allow a minute
// of grace before a missing pod means the capture was abandoned, even with a stored size.
func snapshotCaptureExpired(b *templateBuild) bool {
	return b.CreatedAt != nil && time.Since(*b.CreatedAt) >= snapshotWait+time.Minute
}

func snapshotCapturing(b *templateBuild) bool {
	return b.Status == sandbox.BuildBuilding && b.SizeBytes == 0 && b.CreatedAt != nil && !snapshotCaptureExpired(b)
}

// dropLayer deletes the layer a snapshot staged in the bucket and takes it off the template's StagedLayers, which reserve
// its bytes: a project stages at most maxConcurrent layers of maxSnapshotBytes at a time. One that cannot be deleted stays
// on the list, and job sandboxBuildSync tries again.
func (h *Handler) dropLayer(ctx context.Context, cfg sandbox.Config, projectID, templateID, buildID string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	bs, err := buildStorage(cfg)
	if err == nil {
		key := contextKey(projectID, templateID, snapshotHash(buildID))
		_, err = bs.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &bs.bucket, Key: &key})
	}
	if err == nil {
		err = h.sbTemplates.DB().WithTx(ctx, func(tc context.Context) error {
			var t sandboxTemplateDoc
			found, err := h.sbTemplates.GetForUpdate(tc, templateID, &t)
			if err != nil || !found || t.ProjectID != projectID || !slices.Contains(t.StagedLayers, buildID) {
				return err
			}
			t.StagedLayers = slices.DeleteFunc(t.StagedLayers, func(id string) bool { return id == buildID })
			_, err = h.sbTemplates.Replace(tc, t.ID, &t)
			return err
		})
	}
	if err != nil {
		slog.Warn("e2b: delete a snapshot's staged layer", "template", templateID, "build", buildID, "err", err)
	}
}

// checkLayer reads r to its end as a gzip tar (the gzip CRC and length included), reports whether it is whole, and
// returns how many compressed bytes it read. More than limit unpacked bytes are errSnapshotTooLarge: counted as the
// archive's own bytes and as the sizes of its files, which a sparse entry makes larger than its bytes. So are more than
// limit compressed bytes: a gzip stream can go on without unpacking to anything, and the bucket stores all of it.
func checkLayer(r io.Reader, limit int64) (int64, error) {
	cr := &countReader{r: r, max: limit}
	gz, err := gzip.NewReader(cr)
	if err != nil {
		return cr.n, err
	}
	unpacked := &countReader{r: gz, max: limit}
	tr := tar.NewReader(unpacked)
	files := int64(0)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		} else if err != nil {
			return cr.n, err
		}
		if hdr.Size > limit-files {
			return cr.n, errSnapshotTooLarge
		}
		files += hdr.Size
		if _, err := io.Copy(io.Discard, tr); err != nil {
			return cr.n, err
		}
	}
	if _, err = io.Copy(io.Discard, unpacked); err != nil { // past tar's end blocks: the gzip trailer is checked at EOF
		return cr.n, err
	}
	_, err = io.Copy(io.Discard, cr) // gzip stops at its trailer: count anything after it too
	return cr.n, err
}

type countReader struct {
	r   io.Reader
	n   int64
	max int64 // past it Read fails with errSnapshotTooLarge; 0: no limit
}

func (c *countReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	if c.max > 0 && c.n > c.max {
		return n, errSnapshotTooLarge
	}
	return n, err
}

// failSnapshot records a failed snapshot build. The project reads the reason: it gets the public text, the log the cause.
func (h *Handler) failSnapshot(ctx context.Context, projectID, templateID, buildID string, cause error) error {
	slog.Warn("e2b: snapshot failed", "template", templateID, "build", buildID, "err", cause)
	_, reason := e2bError(cause)
	_, _, err := h.finishBuild(ctx, projectID, templateID, buildID, func(_ *sandboxTemplateDoc, b *templateBuild) {
		b.Status, b.Reason = sandbox.BuildError, reason
	}, nil)
	return err
}

// awaitSnapshot waits until the snapshot template's latest build is ready (or failed), finishing it from the assembly
// pod's result if nobody has yet. Idempotent: the background goroutine, a waiting resume or create, and the job
// sandboxBuildSync (after an API restart) may all finish it; only the one that records the result bills it. A failed
// read or record (the store, the cluster) is retried until ctx ends (errSnapshotNotReady): only a missing record is
// errSnapshotGone, and only a failed build is an error of its own.
func (h *Handler) awaitSnapshot(ctx context.Context, c *e2bCaller, templateID, startedBuildID string) (*sandboxTemplateDoc, error) {
	for {
		t, err := h.loadTemplate(ctx, c.templates(), templateID)
		if err == nil && (t == nil || len(t.Builds) == 0) {
			return nil, errSnapshotGone
		}
		if err == nil {
			b := &t.Builds[len(t.Builds)-1]
			switch b.Status {
			case sandbox.BuildReady:
				return t, nil
			case sandbox.BuildError:
				return nil, fmt.Errorf("snapshot failed: %s", b.Reason)
			}
			// Only the follower of this exact build knows the pod was already created.
			if done, err := h.finishSnapshot(ctx, c, t, b, startedBuildID != "" && b.BuildID == startedBuildID); err == nil && done {
				continue
			}
		}
		select {
		case <-ctx.Done():
			return t, errSnapshotNotReady
		case <-time.After(2 * time.Second):
		}
	}
}

// finishSnapshot records a snapshot build once its assembly pod has finished (done = recorded, by this call or another
// one), together with its storage row: a snapshot is never ready without being billed. Until StartSnapshot returns or the capture expires, the pod may still be about to start.
func (h *Handler) finishSnapshot(ctx context.Context, c *e2bCaller, t *sandboxTemplateDoc, b *templateBuild, started bool) (bool, error) {
	st, err := c.ss.BuildPodState(ctx, t.ProjectID, b.BuildID)
	switch {
	case err != nil:
		return false, nil // the cluster may answer next time
	case st == nil && !started && !snapshotCaptureExpired(b):
		return false, nil
	case st == nil || !t.Internal && st.Status == sandbox.BuildWaiting && snapshotCaptureExpired(b):
		reason := "the snapshot assembly disappeared"
		if st != nil {
			// A pause's layer may be the only copy. Only expire named captures.
			if deleted, err := c.ss.DeleteUnscheduledSnapshot(ctx, t.ProjectID, t.ID, b.BuildID, st.Pod.UID); err != nil || !deleted {
				return false, err
			}
			reason = "the snapshot assembly could not be scheduled"
		}
		h.dropLayer(ctx, c.ss.Config(), t.ProjectID, t.ID, b.BuildID)
		err := h.failSnapshot(ctx, t.ProjectID, t.ID, b.BuildID, e2bStatusErr{http.StatusInternalServerError, reason})
		return err == nil, err
	case st.Status != sandbox.BuildReady && st.Status != sandbox.BuildError:
		return false, nil
	}
	capture := terminalBuildCapture(ctx, c, t, b, st)
	h.dropLayer(ctx, c.ss.Config(), t.ProjectID, t.ID, b.BuildID)
	reg := strings.TrimRight(c.ss.Config().TemplateRegistry, "/")
	_, _, err = h.finishBuild(ctx, t.ProjectID, t.ID, b.BuildID, func(ft *sandboxTemplateDoc, fb *templateBuild) {
		capture(fb)
		if st.Status == sandbox.BuildReady {
			fb.Status = sandbox.BuildReady
			fb.Image = fmt.Sprintf("%s/%s/%s@%s", reg, ft.ProjectID, ft.ID, st.Digest)
			ft.Tags["default"] = fb.BuildID
			if fb.Size != nil {
				ft.CPU, ft.MemoryGiB, ft.GPU = fb.Size.CPU, fb.Size.MemoryGiB, fb.Size.GPU
			}
		} else {
			fb.Status, fb.Reason, fb.Step = sandbox.BuildError, st.Reason, st.Step
		}
	}, func(tc context.Context, ft *sandboxTemplateDoc) error {
		if st.Status != sandbox.BuildReady {
			return nil
		}
		return h.billSnapshot(tc, c, t, ft)
	})
	// The terminal worker survives until its bounded prefix archive is stable.
	return err == nil, err
}

// billSnapshot writes the storage row of cur, the template read under its row lock. The build can finish while discard runs:
// never publish a charge after deleteTemplate has frozen the owner and begun to archive its row.
func (h *Handler) billSnapshot(ctx context.Context, c *e2bCaller, t, cur *sandboxTemplateDoc) error {
	if cur.Deleting || cur.ProjectID != t.ProjectID || cur.ServiceID != t.ServiceID {
		return nil
	}
	return h.writeSnapshotStorageRow(ctx, c, cur)
}

// snapshotStorageRow writes the storage row of a snapshot that is ready already: one that an older version recorded without
// its row, or with the size from before it was taken again.
func (h *Handler) snapshotStorageRow(ctx context.Context, c *e2bCaller, t *sandboxTemplateDoc) error {
	return h.sbTemplates.DB().WithTx(ctx, func(tc context.Context) error {
		var cur sandboxTemplateDoc
		found, err := h.sbTemplates.GetForUpdate(tc, t.ID, &cur)
		if err != nil || !found {
			return err
		}
		return h.billSnapshot(tc, c, t, &cur)
	})
}

func snapshotSizeGB(t *sandboxTemplateDoc) float64 { return float64(templateStoredSize(t)) / (1 << 30) }

// writeSnapshotStorageRow bills the stored snapshot by size (SANDBOX_SNAPSHOT, hourly per GB) from the moment it is ready.
// A retaken named snapshot keeps successful history and its original storage-row
// start. Exact duplicate immutable images count once (max captured layer bytes);
// distinct retained digests remain additive. Physical registry pruning stays HOLD.
func (h *Handler) writeSnapshotStorageRow(ctx context.Context, c *e2bCaller, t *sandboxTemplateDoc) error {
	kind := "snapshot"
	if t.Internal {
		kind = "pause"
	}
	now := time.Now().UTC()
	data := map[string]any{"name": t.Name, "kind": kind, "sizeGB": snapshotSizeGB(t), "createdAt": now.Format(time.RFC3339)}
	cr, err := h.cloud.FindByServiceIDAndExternalID(ctx, c.es.ID, t.ID)
	if err != nil {
		return err
	}
	if cr != nil {
		if cr.ProjectID != c.proj.ID || cr.Type != cloud.TypeSandboxSnapshot {
			return errors.New("snapshot usage row belongs to another resource")
		}
		if prev, _ := cr.Data["createdAt"].(string); prev != "" {
			data["createdAt"] = prev
		}
		cr.Data, cr.UpdatedAt = data, &now
		saved, err := h.cloud.Update(ctx, cr)
		if err == nil && saved == nil {
			err = errors.New("snapshot usage row changed meanwhile")
		}
		return err
	}
	region := c.proj.ServiceRegion(c.es.ID)
	if region == "" {
		region = c.es.SandboxRegion()
	}
	_, err = h.cloud.Insert(ctx, &cloud.CloudResource{ServiceID: c.es.ID, Region: region, ProjectID: c.proj.ID,
		Type: cloud.TypeSandboxSnapshot, ExternalID: t.ID, Data: data, CreatedAt: &now, UpdatedAt: &now})
	return err
}

// dropSnapshot removes a snapshot template: its record, assembly pod, layer and storage billing (deleteTemplate).
// The image stays in the registry while anything runs from it; the prune takes it after that.
func (h *Handler) dropSnapshot(ctx context.Context, c *e2bCaller, templateID string) error {
	if templateID == "" {
		return nil
	}
	if h.sbTemplates == nil {
		return errors.New("snapshot store not available")
	}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	var t sandboxTemplateDoc
	found, err := h.sbTemplates.Get(cleanup, templateID, &t)
	if err != nil || !found {
		return err // template removal follows archival, so a completed cleanup can be retried
	}
	if t.ProjectID != c.proj.ID || cmp.Or(t.ServiceID, c.es.ID) != c.es.ID || t.ServiceID == "" && c.several || !t.Internal || t.Kind != "snapshot" {
		return errors.New("snapshot ownership could not be verified")
	}
	// Internal snapshot teardown owns the terminal assembly worker even if its
	// output archive was awaiting recapture. Remove it before its last DB owner.
	for _, b := range t.Builds {
		if buildPinActive(b) {
			return errBuildPinState
		}
		if err := c.ss.DeleteBuild(cleanup, b.BuildID); err != nil {
			return err
		}
	}
	if err := h.deleteTemplate(cleanup, c.ss, &t); err != nil {
		slog.Error("e2b: drop snapshot failed", "template", templateID)
		return err
	}
	return nil
}

// ---- pause / resume --------------------------------------------------------------------------------------------

func (h *Handler) loadPaused(ctx context.Context, projectID, id string) *pausedSandbox {
	if h.sbPaused == nil || !sandbox.ValidID(id) {
		return nil
	}
	var p pausedSandbox
	if found, err := h.sbPaused.Get(ctx, id, &p); err != nil || !found || p.ProjectID != projectID {
		return nil
	}
	return &p
}

// pauseSandbox captures a running sandbox's filesystem, saves its CR as "pausing" and answers: from here on it lists as
// paused. It keeps running (and billing) while finishPause, in the background, waits for its snapshot image; only an
// image that is pushed lets the sandbox be deleted, and a failed assembly drops the pause, so the sandbox runs on and
// a pause never loses files it answered 204 for. Files written after the capture are not kept.
func (h *Handler) pauseSandbox(ctx context.Context, c *e2bCaller, id string) error {
	if err := h.savedLifecycleSourceScope(ctx, c, id); err != nil {
		return err
	}
	if err := savedLifecycleAdmission(c.ss.Config()); err != nil {
		return err
	}
	if err := h.snapshotsOn(c); err != nil {
		return err
	}
	if h.sbSafety != nil && ctx.Value(captureLockKey{}) != id {
		return h.underCaptureLock(ctx, c.es.ID, c.proj.ID, id, captureLockWait, func(ctx context.Context) error {
			return h.pauseSandbox(context.WithValue(ctx, captureLockKey{}, id), c, id)
		})
	}
	if err := h.snapshotsOn(c); err != nil {
		return err
	}
	if p := h.callerPaused(ctx, c, id); p != nil && (p.State == "" || p.State == pausedDiscarding || p.leased(time.Now())) {
		if p.State == pausedResuming || p.State == pausedDiscarding {
			return errSandboxBusy
		}
		return errAlreadyPaused // also while pausing: autoPause runs every minute, it must not capture again
	}
	saved, err := c.ss.SavedSandbox(ctx, c.proj.ID, id)
	if err != nil {
		return err
	}
	t, err := h.snapshotSandbox(ctx, c, id, "", true, nil)
	if err != nil {
		return err
	}
	ctx = context.WithoutCancel(ctx) // the capture is stored: record it whatever the client does
	now := time.Now().UTC()
	d := &pauseDrive{id: id, templateID: t.ID, lease: now.Add(pauseLease)}
	// Claim the id: a resume seeing "pausing" waits (or cancels the pause), a kill ends it.
	err = h.sbPaused.DB().WithTx(ctx, func(tc context.Context) error {
		if err := h.lockPaused(tc, id); err != nil {
			return err
		}
		var cur pausedSandbox
		found, err := h.sbPaused.GetForUpdate(tc, id, &cur)
		if err != nil {
			return err
		}
		switch {
		case found && cur.ProjectID != c.proj.ID:
			return sandbox.ErrNotFound
		case found && (cur.State == pausedDiscarding || cur.leased(now)):
			return errSandboxBusy
		case found && cur.State == "":
			return errAlreadyPaused
		}
		// A kill that came during the capture deleted the sandbox: it must not come back as paused. A kill takes this
		// lock too (e2bKill), so none can land between this check and the record.
		if err := c.ss.Alive(ctx, c.proj.ID, id); err != nil {
			return err
		}
		if cr := h.e2bRow(ctx, c, id); cr != nil && cr.Data["status"] == sandbox.StatusDeleted {
			return sandbox.ErrNotFound
		}
		// No record, or an expired pause/resume of this (live) sandbox: take it over.
		if found && cur.TemplateID != t.ID {
			defer h.dropSnapshot(ctx, c, cur.TemplateID)
		}
		lease := d.lease
		return h.sbPaused.Upsert(tc, id, &pausedSandbox{ID: id, ProjectID: c.proj.ID, ServiceID: c.es.ID, TemplateID: t.ID,
			Saved: saved, PausedAt: &now, State: pausedPausing, LeaseUntil: &lease, AbuseGuard: abuseGuardFrom(ctx)})
	})
	if err != nil {
		h.dropSnapshot(ctx, c, t.ID)
		return err
	}
	// Hold the sandbox until finishPause is done with it: an end that comes while the image is assembled must not
	// remove the original before the copy is usable. abandonPause puts its own end back.
	if end, ok := savedShutdown(saved); ok && end.Before(now.Add(pauseHold)) {
		if err := c.ss.ShutdownAt(ctx, c.proj.ID, id, now.Add(pauseHold)); err != nil {
			h.abandonPause(ctx, c, d, err)
			return err
		}
	}
	go h.finishPause(c, d)
	return nil
}

// pauseDrive is one driver's hold on a pause (finishPause): the record is its own while it carries the drive's
// template and the lease the drive wrote last. Every step renews that lease.
type pauseDrive struct {
	id, templateID string
	mu             sync.Mutex
	lease          time.Time
}

// errPauseTaken: another driver holds the pause (it took over a lease this one let lapse).
var errPauseTaken = errors.New("another driver holds the pause")

// driveStep applies fn to the record if the drive still holds it and renews the lease; fn returns true to delete the
// record, and a State it sets to "" ends the transition (no lease). errPauseMoved: the pause was cancelled, killed or
// replaced; errPauseTaken: another driver holds it.
func (h *Handler) driveStep(ctx context.Context, c *e2bCaller, d *pauseDrive, fn func(p *pausedSandbox) (remove bool)) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := savedLifecycleAdmission(c.ss.Config()); err != nil {
		return err
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	lease := time.Now().UTC().Add(pauseLease)
	err := h.updatePaused(ctx, c.proj.ID, d.id, func(p *pausedSandbox) (bool, error) {
		switch {
		case p.TemplateID != d.templateID || p.State != pausedPausing && p.State != pausedStopping:
			return false, errPauseMoved
		case p.LeaseUntil == nil || !p.LeaseUntil.Equal(d.lease):
			return false, errPauseTaken
		}
		p.LeaseUntil = &lease
		remove := fn(p)
		if p.State == "" {
			p.LeaseUntil = nil
		}
		return remove, nil
	})
	if errors.Is(err, sandbox.ErrNotFound) {
		return errPauseMoved
	}
	if err == nil {
		d.lease = lease
	}
	return err
}

// renewPause keeps the drive's lease alive until ctx ends; a pause that moved on stops the drive's wait (stop).
func (h *Handler) renewPause(ctx context.Context, c *e2bCaller, d *pauseDrive, stop context.CancelFunc) {
	if savedLifecycleAdmission(c.ss.Config()) != nil {
		stop()
		return
	}

	tick := time.NewTicker(pauseRenew)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		err := h.driveStep(ctx, c, d, func(*pausedSandbox) bool { return false })
		if errors.Is(err, errPauseMoved) || errors.Is(err, errPauseTaken) {
			stop()
			return
		}
	}
}

// redrivePauses takes over the pauses whose driver stopped renewing them (the portal restarted mid-pause) and finishes
// each as its driver would have, so a pause answered 204 never stays half-done, running and billing.
func (h *Handler) redrivePauses(ctx context.Context, es *externalservice.ExternalService, ss *sandbox.Service) {
	if ctx.Err() != nil || savedLifecycleAdmission(ss.Config()) != nil {
		return
	}

	var ps []pausedSandbox
	if err := h.sbPaused.Find(ctx, pgdoc.M{"serviceId": es.ID, "state": pgdoc.M{"$in": []any{pausedPausing, pausedStopping}}}, &ps); err != nil {
		slog.Warn("autopause: list unfinished pauses", "service", es.ID, "err", err)
		return
	}
	for _, p := range ps {
		if p.leased(time.Now()) {
			continue
		}
		proj, err := h.svc.repo.FindByID(ctx, p.ProjectID)
		if err != nil || proj == nil {
			continue
		}
		c, err := h.callerOn(ctx, nil, proj, es, ss)
		if err != nil {
			continue
		}
		d := &pauseDrive{id: p.ID, templateID: p.TemplateID}
		if err := h.updatePaused(ctx, proj.ID, p.ID, func(cur *pausedSandbox) (bool, error) {
			if cur.TemplateID != p.TemplateID || cur.State != pausedPausing && cur.State != pausedStopping || cur.leased(time.Now()) {
				return false, errPauseMoved
			}
			d.lease = time.Now().UTC().Add(pauseLease)
			cur.LeaseUntil = &d.lease
			return false, nil
		}); err != nil {
			continue
		}
		slog.Info("e2b: taking over an unfinished pause", "sandbox", p.ID, "project", p.ProjectID, "state", p.State)
		go h.finishPause(c, d)
	}
}

// savedShutdown is the time the cluster removes the sandbox saved (spec.shutdownTime); false when it has none.
func savedShutdown(saved map[string]any) (time.Time, bool) {
	spec, _ := saved["spec"].(map[string]any)
	s, _ := spec["shutdownTime"].(string)
	t, err := time.Parse(time.RFC3339, s)
	return t, err == nil
}

// errPauseMoved: the paused record is no longer the pause the caller holds (cancelled, killed, or further along).
var errPauseMoved = errors.New("the pause moved on")

// finishPause completes a pause once its snapshot image is pushed: the record goes to "stopping", the sandbox is
// deleted, the record to paused. A connect or a kill that ended the pause meanwhile leaves the sandbox alone. The image
// is followed until it is ready or its build fails, however old the pause (a re-drive after an outage too): past the
// pause's hold the cluster has removed the sandbox and the image is the only copy of its files. Only a failed build
// ends the pause, and the sandbox, if it still exists, runs on. It renews its lease all along; a portal that stops
// leaves the lease to lapse, and the autoPause tick runs this again (redrivePauses).
// ponytail: no time bound of its own; the build pod's activeDeadlineSeconds (BuildTimeout) ends a slow build, but one
// never scheduled keeps this drive (and its lease) alive.
func (h *Handler) finishPause(c *e2bCaller, d *pauseDrive) {
	if savedLifecycleAdmission(c.ss.Config()) != nil {
		return
	}

	id, templateID := d.id, d.templateID
	ctx := context.Background()
	held, moved := context.WithCancel(ctx) // ends when the pause moves on (renewPause)
	defer moved()
	rctx, stopRenew := context.WithCancel(ctx)
	defer stopRenew()
	go h.renewPause(rctx, c, d, moved)
	ready, err := h.awaitSnapshot(held, c, templateID, "")
	if err == nil && ready.defaultBuild() == nil {
		err = errors.New("no ready build")
	}
	if err != nil {
		h.abandonPause(ctx, c, d, err)
		return
	}
	// Automatic pauses release their capture lock while assembling the image.
	// Reacquire it before the final authorization and deletion so a native exec
	// cannot begin between those two steps. Manual/E2B pauses retain their behavior.
	finish := func(ctx context.Context) error { return h.stopPausedSource(ctx, c, d) }
	var p pausedSandbox
	found, readErr := h.sbPaused.Get(ctx, id, &p)
	if readErr != nil {
		slog.Warn("sandbox pause: state unavailable; retaining source and copy", "sandbox", id)
		return
	}
	if !found || p.ProjectID != c.proj.ID {
		return
	}
	if p.AbuseGuard != nil {
		err = h.underCaptureLock(ctx, c.es.ID, c.proj.ID, id, captureLockWait, func(ctx context.Context) error {
			// If the source already expired, the usable image is the only copy;
			// no destructive action remains to authorize. Never discard that copy.
			if err := c.ss.Alive(ctx, c.proj.ID, id); errors.Is(err, sandbox.ErrNotFound) {
				return finish(ctx)
			}
			if err := h.authorizeAbuseAction(ctx, c.es.ID, p.AbuseGuard); err != nil {
				return err
			}
			return finish(ctx)
		})
	} else {
		err = finish(ctx)
	}
	if err != nil && !errors.Is(err, errPauseMoved) && !errors.Is(err, errPauseTaken) {
		h.abandonPause(ctx, c, d, err)
	}
}

func (h *Handler) stopPausedSource(ctx context.Context, c *e2bCaller, d *pauseDrive) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := savedLifecycleAdmission(c.ss.Config()); err != nil {
		return err
	}

	id := d.id
	if err := h.driveStep(ctx, c, d, func(p *pausedSandbox) bool {
		p.State = pausedStopping
		return false
	}); err != nil {
		return err
	}
	var err error
	// A sandbox that is gone already (its end came while the image was assembled) is paused all the same: the image
	// holds its files.
	if _, gerr := c.ss.GetSandbox(ctx, c.proj.ID, id); !errors.Is(gerr, sandbox.ErrNotFound) {
		if cr := h.e2bRow(ctx, c, id); cr != nil {
			err = h.sandboxDelete(ctx, c.es, c.proj, cr)
		} else {
			err = c.ss.DeleteSandbox(ctx, c.proj.ID, id)
		}
		if err != nil { // the image is ready: the pause is given up only while the original still holds the files
			if _, gerr := c.ss.GetSandbox(ctx, c.proj.ID, id); !errors.Is(gerr, sandbox.ErrNotFound) {
				return err
			}
		}
		waitGone(ctx, c, id, time.Minute)
	}
	if err := h.driveStep(ctx, c, d, func(p *pausedSandbox) bool {
		p.State = ""
		return false
	}); err != nil {
		slog.Warn("e2b: pause done, its record moved on", "sandbox", id, "err", err)
		return err
	}
	slog.Info("e2b: paused", "sandbox", id, "project", c.proj.ID, "template", d.templateID)
	return nil
}

// abandonPause ends a pause that cannot complete: the record (if the drive still holds it) and the snapshot go, the
// sandbox keeps running, to its own end again, or a few minutes when that has passed (an autoPause one is then paused
// again by the next tick instead of removed at once).
func (h *Handler) abandonPause(ctx context.Context, c *e2bCaller, d *pauseDrive, cause error) {
	if ctx.Err() != nil || savedLifecycleAdmission(c.ss.Config()) != nil {
		return
	}

	// A guarded pause may be abandoned only when the original is positively
	// known alive. An outage/expired source can leave this image as the only
	// copy; retain its record for redrive instead of treating unknown as alive.
	var current pausedSandbox
	found, readErr := h.sbPaused.Get(ctx, d.id, &current)
	if readErr != nil {
		return
	} // unknown ownership/state never authorizes deleting a copy
	if found && current.AbuseGuard != nil {
		if err := c.ss.OriginalSourceAlive(ctx, current.AbuseGuard.Sample); err != nil {
			slog.Warn("sandbox abuse: retaining pause copy; original source not known alive", "sandbox", d.id)
			return
		}
	}
	var saved map[string]any
	var identityChanged bool
	err := h.driveStep(ctx, c, d, func(p *pausedSandbox) bool {
		// Recheck at the owning-record mutation too: the source may have been
		// replaced since the outer liveness read.
		if p.AbuseGuard != nil && c.ss.OriginalSourceAlive(ctx, p.AbuseGuard.Sample) != nil {
			identityChanged = true
			return false
		}
		saved = p.Saved
		return true
	})
	if identityChanged {
		return
	}
	if errors.Is(err, errPauseTaken) {
		return // another driver carries the pause on, with this snapshot
	}
	if err != nil {
		return // do not delete a snapshot whose owning record could not be removed
	}
	h.dropSnapshot(ctx, c, d.templateID)
	if end, ok := savedShutdown(saved); ok {
		end = laterOf(end, time.Now().Add(pauseRetryEnd))
		if serr := c.ss.ShutdownAt(ctx, c.proj.ID, d.id, end); serr != nil && !errors.Is(serr, sandbox.ErrNotFound) {
			slog.Warn("e2b: restoring the end of a sandbox whose pause failed", "sandbox", d.id, "err", serr)
		}
	}
	slog.Error("e2b: pause failed, the sandbox keeps running", "sandbox", d.id, "project", c.proj.ID, "err", cause)
}

func laterOf(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

// cancelPause ends a pause whose image is not ready yet, so a connect gets the sandbox (which still runs and holds
// every file) at once. false: there is no such pause (it is gone, or its sandbox is already being deleted), or the
// sandbox no longer runs: the snapshot is then the only copy of its files, so the pause goes on and the connect waits.
func (h *Handler) cancelPause(ctx context.Context, c *e2bCaller, id string) bool {
	if ctx.Err() != nil || savedLifecycleAdmission(c.ss.Config()) != nil {
		return false
	}

	var tpl string
	if err := h.updatePaused(ctx, c.proj.ID, id, func(p *pausedSandbox) (bool, error) {
		if p.State != pausedPausing {
			return false, errPauseMoved
		}
		if c.ss.Alive(ctx, c.proj.ID, id) != nil {
			return false, errPauseMoved
		}
		if p.AbuseGuard != nil && c.ss.OriginalSourceAlive(ctx, p.AbuseGuard.Sample) != nil {
			return false, errSandboxBusy // a same-name replacement does not hold the captured files
		}
		tpl = p.TemplateID
		return true, nil
	}); err != nil {
		return false
	}
	h.dropSnapshot(context.WithoutCancel(ctx), c, tpl)
	slog.Info("e2b: pause cancelled by a connect", "sandbox", id, "project", c.proj.ID)
	return true
}

// POST /sandboxes/{sandboxID}/pause {memory}
func (h *Handler) e2bPause(w http.ResponseWriter, r *http.Request) {
	c := e2bFrom(r)
	id := chi.URLParam(r, "sandboxID")
	if _, ok := memoryFlag(w, r); !ok {
		return
	}
	if err := h.pauseSandbox(r.Context(), c, id); err != nil {
		h.e2bSnapshotFail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) e2bSnapshotFail(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, sandbox.ErrNotRunning):
		e2bErr(w, http.StatusConflict, "the sandbox is not running")
	case errors.Is(err, sandbox.ErrBadBuild):
		e2bErr(w, http.StatusBadRequest, err.Error())
	default:
		e2bFail(w, err)
	}
}

// startSaved creates a sandbox from a saved CR on image (resume or fork), under the project quota, and waits for it.
func (h *Handler) startSaved(ctx context.Context, c *e2bCaller, saved map[string]any, image string, timeoutSeconds int) (string, error) {
	id, _, err := h.startSavedReady(ctx, c, saved, image, timeoutSeconds)
	return id, err
}
func digSavedScope(saved map[string]any, projectID string) error {
	md, _ := saved["metadata"].(map[string]any)
	labels, _ := md["labels"].(map[string]any)
	id, _ := md["name"].(string)
	if md["namespace"] != sandbox.NamespaceFor(projectID) || labels[sandbox.LabelProject] != projectID || !sandbox.ValidID(id) {
		return sandbox.ErrNotFound
	}
	return nil
}

func (h *Handler) startSavedReady(ctx context.Context, c *e2bCaller, saved map[string]any, image string, timeoutSeconds int) (string, *cloud.CloudResource, error) {
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}
	if digSavedScope(saved, c.proj.ID) != nil {
		return "", nil, sandbox.ErrNotFound
	}
	if _, err := sandbox.ShutdownTimeFor(c.ss.Config(), time.Now(), timeoutSeconds); err != nil {
		return "", nil, e2bStatusErr{http.StatusBadRequest, err.Error()}
	}
	if err := savedLifecycleAdmission(c.ss.Config()); err != nil {
		return "", nil, err
	}
	if err := sandbox.CheckSavedRuntimeImage(c.ss.Config(), c.proj.ID, image); err != nil {
		return "", nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, c.ss.Config().Startup.Duration()+time.Minute)
	defer cancel()
	sandbox.ArmSavedStartup(saved, c.ss.Config(), timeoutSeconds, time.Now())
	md, _ := saved["metadata"].(map[string]any)
	id, _ := md["name"].(string)
	spec, _ := saved["spec"].(map[string]any)
	shutdown, err := time.Parse(time.RFC3339, fmt.Sprint(spec["shutdownTime"]))
	if err != nil {
		return "", nil, err
	}

	row, err := h.withBillingAdmission(ctx, c.proj, func(locked context.Context) (*cloud.CloudResource, error) {
		return h.startSavedResource(locked, c, saved, id, image, shutdown)
	})
	if err != nil {
		return "", nil, err
	}
	if err := h.e2bWaitReady(ctx, c, row); err != nil {
		h.cleanupFailedStartup(ctx, c, row)
		return "", nil, e2bStatusErr{http.StatusServiceUnavailable, "the sandbox did not start in time"}
	}
	if err := startupResponseAlive(ctx, row.Data); err != nil {
		h.cleanupFailedStartup(ctx, c, row)
		return "", nil, err
	}
	return id, row, nil
}

func (h *Handler) startSavedResource(ctx context.Context, c *e2bCaller, saved map[string]any, id, image string, shutdown time.Time) (*cloud.CloudResource, error) {
	q := c.es.SandboxProjectQuota(c.proj.Quota)
	if err := h.withSandboxStart(ctx, c.es.ID, func(tc context.Context) error { return c.ss.ResumeSandbox(tc, c.proj.ID, saved, image, shutdown, &q) }); err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	// A new billing row: the old one (DELETED at the pause) is archived, and the charge rates archived rows to their end.
	if old := h.e2bRow(ctx, c, id); old != nil {
		if old.Data["status"] != sandbox.StatusDeleted {
			sandbox.MarkVanished(old, now)
		}
		if err := h.cloud.DeleteAndArchive(ctx, old, now); err != nil {
			slog.Warn("e2b: archive the row of the paused sandbox", "sandbox", id, "err", err)
		}
	}
	region := c.proj.ServiceRegion(c.es.ID)
	if region == "" {
		region = c.es.SandboxRegion()
	}
	row, err := h.cloud.Insert(ctx, &cloud.CloudResource{ServiceID: c.es.ID, Region: region, ProjectID: c.proj.ID,
		Type: cloud.TypeSandbox, ExternalID: id, Data: sandbox.PayloadOf(saved), CreatedAt: &now, UpdatedAt: &now})
	if err != nil {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		_ = c.ss.DeleteSandbox(cleanup, c.proj.ID, id)
		cancel()
	}
	return row, err
}

// resumePaused brings a paused sandbox back under its id and returns its E2B Sandbox. It passes the usage gate first:
// a suspended project or profile keeps its snapshot but cannot bring it back (D9).
func (h *Handler) resumePaused(ctx context.Context, c *e2bCaller, p *pausedSandbox, timeoutSeconds int) (map[string]any, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if p == nil || p.ProjectID != c.proj.ID || p.ServiceID != c.es.ID || !sandbox.ValidID(p.ID) {
		return nil, sandbox.ErrNotFound
	}
	if err := h.sandboxUsageGate(ctx, c.proj, c.es); err != nil {
		return nil, err
	}
	if _, err := sandbox.ShutdownTimeFor(c.ss.Config(), time.Now(), timeoutSeconds); err != nil {
		return nil, e2bStatusErr{http.StatusBadRequest, err.Error()}
	}
	if err := savedLifecycleAdmission(c.ss.Config()); err != nil {
		return nil, err
	}
	// Claim the resume: exactly one caller brings the sandbox back; a concurrent one waits for it and answers with the
	// same sandbox; a pause under way is waited for, and one whose image is still not ready after PauseJoinWait is
	// cancelled: the sandbox still runs, so the caller gets it as it is.
	joinUntil := time.Now().Add(PauseJoinWait)
	for attempt := 0; ; attempt++ {
		out, err := h.claimResume(ctx, c.proj.ID, p)
		if errors.Is(err, sandbox.ErrNotFound) || out == claimJoined {
			return h.awaitResumed(ctx, c, p.ID) // resumed (or killed) by someone else
		}
		if err != nil {
			return nil, err
		}
		if attempt > 70 {
			return nil, errSandboxBusy
		}
		switch out {
		case claimPausing:
			if time.Now().After(joinUntil) && h.cancelPause(ctx, c, p.ID) {
				// It runs on as a resumed one would: for timeoutSeconds from now, not to the pause's hold.
				if _, err := c.ss.SetTimeout(ctx, c.proj.ID, p.ID, timeoutSeconds); err != nil && !errors.Is(err, sandbox.ErrNotFound) {
					return nil, err
				}
				return h.awaitResumed(ctx, c, p.ID)
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Second):
			}
			continue
		case claimStaleResume:
			// Lease age and Alive/absence are not proof that a prior apply had no effect.
			return nil, errSandboxBusy
		case claimStalePause:
			if c.ss.Alive(ctx, c.proj.ID, p.ID) == nil {
				// The crashed pause never removed the sandbox, or the crashed resume already started it: it runs.
				// Finish by dropping the pause (unless a driver took it over meanwhile).
				dctx := context.WithoutCancel(ctx)
				var tpl string
				if err := h.updatePaused(dctx, c.proj.ID, p.ID, func(cur *pausedSandbox) (bool, error) {
					if cur.State != pausedPausing && cur.State != pausedStopping || cur.leased(time.Now()) {
						return false, errPauseMoved
					}
					if cur.AbuseGuard != nil && c.ss.OriginalSourceAlive(dctx, cur.AbuseGuard.Sample) != nil {
						return false, errSandboxBusy // never adopt a replacement and discard the original files
					}
					tpl = cur.TemplateID
					return true, nil
				}); err != nil {
					if errors.Is(err, errSandboxBusy) {
						return nil, err
					}
					continue
				}
				h.dropSnapshot(dctx, c, tpl)
				// It runs on as a resumed one would: for timeoutSeconds from now, not to the dead pause's hold.
				if _, err := c.ss.SetTimeout(ctx, c.proj.ID, p.ID, timeoutSeconds); err != nil && !errors.Is(err, sandbox.ErrNotFound) {
					return nil, err
				}
				return h.awaitResumed(ctx, c, p.ID)
			}
			_ = h.updatePaused(ctx, c.proj.ID, p.ID, func(cur *pausedSandbox) (bool, error) {
				if (cur.State == pausedPausing || cur.State == pausedStopping) && !cur.leased(time.Now()) {
					cur.State, cur.LeaseUntil = "", nil
				}
				return false, nil
			})
			continue
		}
		break // claimed
	}
	// The claim holds for resumeLease: give up before it lapses, so a second caller can never take over a resume
	// that is still starting the sandbox (and archive its billing row).
	ctx, cancel := context.WithTimeout(ctx, resumeLease-time.Minute)
	defer cancel()
	release := func(cause error) (map[string]any, error) {
		_ = h.updatePaused(context.WithoutCancel(ctx), c.proj.ID, p.ID, func(cur *pausedSandbox) (bool, error) {
			if cur.State == pausedResuming && !cur.ResumeUncertain {
				cur.State, cur.LeaseUntil = "", nil
			}
			return false, nil
		})
		return nil, cause
	}
	if !waitGone(ctx, c, p.ID, 30*time.Second) {
		return release(errSandboxBusy)
	}
	t, err := h.awaitSnapshot(ctx, c, p.TemplateID, "")
	if err != nil {
		if errors.Is(err, errSnapshotNotReady) {
			return release(err)
		}
		return release(e2bStatusErr{http.StatusInternalServerError, "the paused sandbox's snapshot is not usable: " + err.Error()})
	}
	if t.defaultBuild() == nil {
		return release(e2bStatusErr{http.StatusInternalServerError, "the paused sandbox's snapshot is not usable"})
	}
	// Publish the no-takeover marker before the external apply. Any ambiguous
	// launch/cleanup response retains this owner and snapshot for operator recovery.
	if err := h.updatePaused(ctx, c.proj.ID, p.ID, func(cur *pausedSandbox) (bool, error) {
		if cur.State != pausedResuming || cur.ResumeUncertain {
			return false, errSandboxBusy
		}
		cur.ResumeUncertain = true
		return false, nil
	}); err != nil {
		return release(err)
	}
	id, readyRow, err := h.startSavedReady(ctx, c, p.Saved, t.defaultBuild().Image, timeoutSeconds)
	if err != nil {
		return release(err)
	}
	// Access is part of usable success. Do not drop the retryable snapshot or
	// lease while a late/failed access read could leave the caller with no sandbox.
	a, err := h.savedStartupAccessRow(ctx, c, id, readyRow)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := startupResponseAlive(ctx, readyRow.Data); err != nil {
		h.cleanupFailedStartup(ctx, c, readyRow)
		return nil, err
	}
	end, _ := time.Parse(time.RFC3339, fmt.Sprint(readyRow.Data["shutdownTime"]))
	cleanupEnd := time.Now().Add(30 * time.Second)
	if end.Before(cleanupEnd) {
		cleanupEnd = end
	}
	dctx, cancelDone := context.WithDeadline(ctx, cleanupEnd)
	defer cancelDone()
	if _, err := h.sbPaused.DeleteByID(dctx, p.ID); err != nil {
		return nil, err
	}
	h.dropSnapshot(dctx, c, p.TemplateID)
	if err := startupResponseAlive(ctx, readyRow.Data); err != nil {
		h.cleanupFailedStartup(ctx, c, readyRow)
		return nil, err
	}
	tpl, _ := sandbox.PayloadOf(p.Saved)["template"].(string)
	return c.e2bSandbox(id, tpl, a), nil
}

// POST /sandboxes/{sandboxID}/resume {timeout}
func (h *Handler) e2bResume(w http.ResponseWriter, r *http.Request) {
	c := e2bFrom(r)
	var b struct {
		Timeout *int  `json:"timeout"`
		Memory  *bool `json:"memory"`
	}
	if !decodeE2B(w, r, &b) {
		return
	}
	id := chi.URLParam(r, "sandboxID")
	p := h.callerPaused(r.Context(), c, id)
	if p == nil {
		if _, err := c.ss.GetSandbox(r.Context(), c.proj.ID, id); err == nil {
			e2bErr(w, errAlreadyRunning.code, errAlreadyRunning.msg)
		} else {
			e2bErr(w, http.StatusNotFound, "sandbox not found")
		}
		return
	}
	timeout := 300
	if b.Timeout != nil {
		timeout = *b.Timeout
	}
	sb, err := h.resumePaused(r.Context(), c, p, timeout)
	if err != nil {
		e2bFail(w, err)
		return
	}
	e2bJSON(w, http.StatusCreated, sb)
}

// pausedListed renders a paused sandbox as ListedSandbox / SandboxDetail.
func pausedListed(p *pausedSandbox) map[string]any {
	out := e2bListed(p.ID, sandbox.PayloadOf(p.Saved))
	out["state"] = "paused"
	if p.PausedAt != nil {
		out["endAt"] = p.PausedAt.Format(time.RFC3339)
		if out["startedAt"] == "" { // the saved CR has no status: the SDK requires a timestamp
			out["startedAt"] = out["endAt"]
		}
	}
	return out
}

func (h *Handler) projectPaused(ctx context.Context, projectID string) ([]pausedSandbox, error) {
	if h.sbPaused == nil {
		return nil, nil
	}
	var ps []pausedSandbox
	err := h.sbPaused.Find(ctx, pgdoc.M{"projectId": projectID}, &ps)
	return ps, err
}

// ---- snapshots / fork ------------------------------------------------------------------------------------------

// POST /sandboxes/{sandboxID}/snapshots {name, memory}
func (h *Handler) e2bSnapshotCreate(w http.ResponseWriter, r *http.Request) {
	c := e2bFrom(r)
	name, ok := memoryFlag(w, r)
	if !ok {
		return
	}
	// A stored snapshot is billed: the same gate as a create.
	if err := h.sandboxUsageGate(r.Context(), c.proj, c.es); err != nil {
		e2bFail(w, err)
		return
	}
	t, err := h.snapshotSandbox(r.Context(), c, chi.URLParam(r, "sandboxID"), name, false, nil)
	if err != nil {
		h.e2bSnapshotFail(w, err)
		return
	}
	h.templateAudit(c, "CLOUD_RESOURCE_CREATE", "", t)
	e2bJSON(w, http.StatusCreated, map[string]any{"snapshotID": t.ID, "names": []string{t.Name}})
}

// GET /snapshots?sandboxID=&name=
func (h *Handler) e2bSnapshotList(w http.ResponseWriter, r *http.Request) {
	c := e2bFrom(r)
	q := r.URL.Query()
	out := []any{}
	ts, err := h.projectTemplates(r.Context(), c.templates())
	if err != nil {
		e2bFail(w, err)
		return
	}
	for _, t := range ts {
		if t.Kind != "snapshot" || len(t.Builds) == 0 || t.defaultBuild() == nil && t.Builds[len(t.Builds)-1].Status == sandbox.BuildError {
			continue
		}
		if s := q.Get("sandboxID"); s != "" && t.SourceSandbox != s {
			continue
		}
		if n := q.Get("name"); n != "" && t.Name != n {
			continue
		}
		out = append(out, map[string]any{"snapshotID": t.ID, "names": []string{t.Name}})
	}
	e2bJSON(w, http.StatusOK, out)
}

// POST /sandboxes/{sandboxID}/fork {timeout, count}
func (h *Handler) e2bFork(w http.ResponseWriter, r *http.Request) {
	c := e2bFrom(r)
	var b struct {
		Timeout *int `json:"timeout"`
		Count   *int `json:"count"`
	}
	if !decodeE2B(w, r, &b) {
		return
	}
	count, timeout := 1, 15 // E2B's defaults
	if b.Count != nil {
		count = *b.Count
	}
	if b.Timeout != nil {
		timeout = *b.Timeout
	}
	if count < 1 || count > maxForkCount {
		e2bErr(w, http.StatusBadRequest, fmt.Sprintf("count must be between 1 and %d", maxForkCount))
		return
	}
	if _, err := sandbox.ShutdownTimeFor(c.ss.Config(), time.Now(), timeout); err != nil {
		e2bErr(w, http.StatusBadRequest, err.Error())
		return
	}
	ctx, arrived := r.Context(), time.Now()
	if err := h.sandboxUsageGate(ctx, c.proj, c.es); err != nil {
		e2bFail(w, err)
		return
	}
	if err := ctx.Err(); err != nil {
		e2bFail(w, err)
		return
	}
	if err := h.savedLifecycleSourceScope(ctx, c, chi.URLParam(r, "sandboxID")); err != nil {
		e2bFail(w, err)
		return
	}
	if err := savedLifecycleAdmission(c.ss.Config()); err != nil {
		e2bFail(w, err)
		return
	}
	if err := h.snapshotsOn(c); err != nil {
		e2bFail(w, err)
		return
	}
	live, err := c.ss.ListSandboxes(ctx, c.proj.ID)
	if err != nil {
		e2bFail(w, err)
		return
	}
	lim := c.ss.Config().WithDefaults().Limits.MaxConcurrent
	if q := c.es.SandboxProjectQuota(c.proj.Quota); q.Sandboxes < lim {
		lim = q.Sandboxes
	}
	if len(live)+count > lim {
		e2bErr(w, http.StatusTooManyRequests, fmt.Sprintf("%v: at most %d sandboxes may run at once", sandbox.ErrQuotaExceeded, lim))
		return
	}
	id := chi.URLParam(r, "sandboxID")
	saved, err := c.ss.SavedSandbox(ctx, c.proj.ID, id)
	if err != nil {
		h.e2bSnapshotFail(w, err)
		return
	}
	// A retry of a fork that answered 503 takes that fork's snapshot, still being assembled or ready, instead of a new
	// one: on a site where the assembly takes longer than SnapshotRequestWait, a new capture each time never finishes.
	t := h.pendingFork(ctx, c.proj.ID, id)
	if t == nil {
		until := arrived.Add(ForkReuseWindow)
		if t, err = h.snapshotSandbox(ctx, c, id, "", true, &until); err != nil {
			h.e2bSnapshotFail(w, err)
			return
		}
	}
	// Answer within the SDK's request timeout: a snapshot not ready by then is kept for a retry (job sandboxBuildSync
	// drops it past ForkReuseWindow) and the call answers 503; a failed one is dropped.
	wctx, cancel := context.WithDeadline(ctx, arrived.Add(SnapshotRequestWait))
	ready, err := h.awaitSnapshot(wctx, c, t.ID, "")
	cancel()
	if err == nil && ready.defaultBuild() == nil {
		err = errSnapshotNotReady
	}
	if errors.Is(err, errSnapshotGone) { // taken by a concurrent fork or past its window: a retry takes a new one
		err = errSnapshotNotReady
	}
	if err != nil {
		if !errors.Is(err, errSnapshotNotReady) {
			h.dropSnapshot(context.WithoutCancel(ctx), c, t.ID)
		}
		h.e2bSnapshotFail(w, err)
		return
	}
	t = ready
	image := t.defaultBuild().Image
	// The forks start in parallel: each waits up to e2bReadyTimeout for envd.
	results := make([]any, count)
	readyRows := make([]*cloud.CloudResource, count)
	tpl, _ := sandbox.PayloadOf(saved)["template"].(string)
	var wg sync.WaitGroup
	for i := range count {
		wg.Go(func() {
			clone, _ := sandbox.CloneSaved(saved)
			newID, readyRow, err := h.startSavedReady(ctx, c, clone, image, timeout)
			var a *sandbox.Access
			if err == nil {
				a, err = h.savedStartupAccessRow(ctx, c, newID, readyRow)
			}
			if err != nil {
				code, msg := e2bError(err)
				results[i] = map[string]any{"error": map[string]any{"code": code, "message": msg}}
				return
			}
			readyRows[i] = readyRow
			results[i] = map[string]any{"sandbox": c.e2bSandbox(newID, tpl, a)}
		})
	}
	wg.Wait()
	// The forks run from the snapshot image; its template record is not needed any more.
	h.dropSnapshot(context.WithoutCancel(ctx), c, t.ID)
	cleanupFork := func(cleanup context.Context, row *cloud.CloudResource) {
		if err := h.sandboxDelete(cleanup, c.es, c.proj, row); err != nil {
			slog.Error("e2b: cleanup after expired fork", "sandbox", row.ExternalID, "err", err)
		}
	}
	deferredCleanup := finalizeForkResults(ctx, readyRows, results, time.Now, cleanupFork)
	// No blocking I/O may run after the final pure lifetime sweep and before
	// writing the selected response. Deferred cleanup is finite and owner-scoped.
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		for _, row := range deferredCleanup {
			if cleanup.Err() != nil {
				return
			}
			cleanupFork(cleanup, row)
		}
	}()
	if ctx.Err() != nil {
		e2bErr(w, http.StatusServiceUnavailable, "fork request canceled before response")
		return
	}
	e2bJSON(w, http.StatusCreated, results)
}

// pendingFork is a fork snapshot of the project's sandbox id still within its reuse window and not failed (nil: none).
// Keyed by project: another project's fork never sees it.
func (h *Handler) pendingFork(ctx context.Context, projectID, sourceID string) *sandboxTemplateDoc {
	var ts []sandboxTemplateDoc
	if err := h.sbTemplates.Find(ctx, pgdoc.M{"projectId": projectID, "sourceSandbox": sourceID, "internal": true}, &ts); err != nil {
		return nil
	}
	now := time.Now()
	for i := range ts {
		t := &ts[i]
		if t.ProjectID == projectID && t.ForkUntil != nil && now.Before(*t.ForkUntil) &&
			len(t.Builds) > 0 && t.Builds[len(t.Builds)-1].Status != sandbox.BuildError {
			return t
		}
	}
	return nil
}

// ---- autoPause -------------------------------------------------------------------------------------------------

// AutoPauseSandboxes pauses every auto-pause sandbox past its end (job sandboxAutoPause, every minute), after taking
// over the pauses a stopped portal left unfinished (redrivePauses). A sandbox whose pause fails runs on to its
// shutdownTime (end + sandbox.AutoPauseGrace), or pauseRetryEnd when that has passed, and a later tick pauses it again.
func (h *Handler) AutoPauseSandboxes(ctx context.Context) {
	if h.sandboxFor == nil || h.sbPaused == nil || h.sbTemplates == nil {
		return
	}
	svcs, err := h.esSvc.List(ctx)
	if err != nil {
		return
	}
	for i := range svcs {
		es := &svcs[i]
		if !es.IsSandbox() {
			continue
		}
		ss, err := h.sandboxFor(es)
		if err != nil || !buildsOn(ss.Config()) || !sandbox.SavedLifecycleAvailable(ss.Config()) {
			continue
		}
		h.redrivePauses(ctx, es, ss) // before listing: a pause taken over is not captured again
		due, err := ss.DueForAutoPause(ctx)
		if err != nil {
			slog.Warn("autopause: list", "service", es.ID, "err", err)
			continue
		}
		// A pause streams its capture before it answers: a few at a time. One still assembling its image is past its end
		// and listed again: errAlreadyPaused, nothing to do.
		var wg sync.WaitGroup
		sem := make(chan struct{}, autoPauseParallel)
		for _, d := range due {
			proj, err := h.svc.repo.FindByID(ctx, d.ProjectID)
			if err != nil || proj == nil {
				continue
			}
			c, err := h.callerOn(ctx, nil, proj, es, ss)
			if err != nil {
				continue
			}
			sem <- struct{}{}
			wg.Go(func() {
				defer func() { <-sem }()
				if err := h.pauseSandbox(ctx, c, d.ID); errors.Is(err, errAlreadyPaused) {
					return
				} else if err != nil {
					slog.Error("autopause: pause", "sandbox", d.ID, "err", err)
					return
				}
				slog.Info("autopause: pausing", "sandbox", d.ID, "project", d.ProjectID)
			})
		}
		wg.Wait()
	}
}

// Wait for the latest capture before resolving the default. During a retake the old default is still ready,
// but assembly can replace it between resolution and pinning. A failed retake leaves the old default usable.
func (h *Handler) awaitIfSnapshot(ctx context.Context, c *e2bCaller, ref string, deadline time.Time) error {
	if h.sbTemplates == nil {
		return nil
	}
	name, tag := splitNameTag(ref)
	if tag != "" && tag != "default" {
		return nil
	}
	t, err := h.loadTemplate(ctx, c.templates(), name)
	if err != nil || t == nil || t.Kind != "snapshot" || len(t.Builds) == 0 || buildTerminal(&t.Builds[len(t.Builds)-1]) {
		return err
	}
	wctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	if last, err := h.awaitSnapshot(wctx, c, t.ID, ""); errors.Is(err, errSnapshotNotReady) {
		// A slow retake need not block a ready image. Launch rechecks the default before pinning it.
		if last != nil && last.defaultBuild() != nil && ctx.Err() == nil {
			return nil
		}
		return err
	}
	return nil
}

type claimOutcome int

const (
	claimed          claimOutcome = iota
	claimJoined                   // another caller is resuming it
	claimPausing                  // a pause is under way
	claimStalePause               // a pause crashed half-way (lease expired)
	claimStaleResume              // a resume crashed half-way (lease expired)
)

// claimResume takes the resume lease on a paused sandbox (filling *p with the record as claimed).
func (h *Handler) claimResume(ctx context.Context, projectID string, p *pausedSandbox) (out claimOutcome, err error) {
	err = h.updatePaused(ctx, projectID, p.ID, func(cur *pausedSandbox) (bool, error) {
		now := time.Now().UTC()
		switch {
		case cur.State == pausedDiscarding:
			return false, errSandboxBusy
		case cur.ResumeUncertain:
			out = claimJoined
			return false, nil
		case cur.State == pausedResuming && cur.leased(now):
			out = claimJoined
			return false, nil
		case (cur.State == pausedPausing || cur.State == pausedStopping) && cur.leased(now):
			out = claimPausing
			return false, nil
		case cur.State == pausedPausing || cur.State == pausedStopping:
			out = claimStalePause
			return false, nil
		case cur.State == pausedResuming:
			out = claimStaleResume
			return false, nil
		}
		lease := now.Add(resumeLease)
		cur.State, cur.LeaseUntil = pausedResuming, &lease
		*p = *cur
		out = claimed
		return false, nil
	})
	return out, err
}

// awaitResumed waits for another caller's resume of the sandbox to finish and answers like it.
func (h *Handler) awaitResumed(ctx context.Context, c *e2bCaller, id string) (map[string]any, error) {
	deadline := time.Now().Add(resumeLease)
	for {
		if p := h.callerPaused(ctx, c, id); p == nil {
			d, err := c.ss.WaitReady(ctx, c.proj.ID, id)
			if err != nil {
				return nil, err
			}
			a, err := committedStartupAccess(ctx, d, time.Now, func(ctx context.Context) (*sandbox.Access, error) { return c.ss.AccessFor(ctx, c.proj.ID, id) })
			if err != nil {
				return nil, err
			}
			if err := startupResponseAlive(ctx, d); err != nil {
				return nil, err
			}
			tpl, _ := d["template"].(string)
			return c.e2bSandbox(id, tpl, a), nil
		} else if p.State != pausedResuming || !p.leased(time.Now()) {
			return nil, errSandboxBusy // the other resume failed; the caller may retry
		}
		if time.Now().After(deadline) {
			return nil, errSandboxBusy
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// killPaused commits the discard intent before touching the snapshot. A repeated delete can finish cleanup after
// a failed request or restart. The caller then kills a sandbox that still runs (a pause still assembling).
func (h *Handler) killPaused(ctx context.Context, c *e2bCaller, p *pausedSandbox) error {
	sameSnapshot := func(cur *pausedSandbox) bool {
		return cur.TemplateID == p.TemplateID && cmp.Or(cur.ServiceID, c.es.ID) == c.es.ID
	}
	// Use the pause lock across both commits, but do not hold a DB transaction during provider cleanup.
	return h.sbPaused.DB().WithAdvisoryLockWait(ctx, pausedLockKey(p.ID), false, time.Second, func(work context.Context) error {
		err := h.updatePaused(work, c.proj.ID, p.ID, func(cur *pausedSandbox) (bool, error) {
			if !sameSnapshot(cur) || cur.ResumeUncertain || cur.State != pausedPausing && cur.leased(time.Now()) {
				return false, errSandboxBusy
			}
			cur.State, cur.LeaseUntil = pausedDiscarding, nil
			return false, nil
		})
		if errors.Is(err, sandbox.ErrNotFound) {
			return nil // another request already advanced it; do not clean up from the stale read
		}
		if err != nil {
			return err
		}
		if err := work.Err(); err != nil {
			return err
		}
		if err := h.dropSnapshot(work, c, p.TemplateID); err != nil {
			return httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable, "Snapshot cleanup did not finish; retry the delete.")
		}
		return h.updatePaused(work, c.proj.ID, p.ID, func(cur *pausedSandbox) (bool, error) {
			if !sameSnapshot(cur) || cur.State != pausedDiscarding {
				return false, errSandboxBusy
			}
			return true, nil
		})
	})
}

// deleteProjectPaused forgets every paused sandbox of the project on the sandbox provider serviceID (project
// teardown; their snapshot templates go with teardownTemplates).
func (h *Handler) deleteProjectPaused(ctx context.Context, projectID, serviceID string) error {
	if h.sbPaused == nil {
		return nil
	}
	all, err := h.projectPaused(ctx, projectID)
	if err != nil {
		return err
	}
	var errs []error
	for _, ps := range all {
		if ps.ServiceID != "" && ps.ServiceID != serviceID {
			continue
		}
		if _, err := h.sbPaused.DeleteByID(ctx, ps.ID); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// ---- wake (autoResume) -----------------------------------------------------------------------------------------

// e2bWakeLimit bounds one wake: the snapshot wait plus a cold start. The proxy stops waiting earlier (its client gets
// 503 + Retry-After) while the wake carries on.
const e2bWakeLimit = resumeLease - time.Minute

// wakePaused resumes the paused sandbox id for the wake endpoint (sandbox_wake.go). The body's tokens must be the
// paused sandbox's own (envd's for the envd port, the traffic token for other ports when it has one), so only someone
// who could talk to the sandbox can wake it. Answers in the portal's envelope, which the proxy reads.
func (h *Handler) wakePaused(w http.ResponseWriter, r *http.Request, bearer, id string, port int, envdToken, trafficToken string) {
	notFound := func() { httpx.Err(w, http.StatusNotFound, http.StatusNotFound, "sandbox not found") }
	if h.sbPaused == nil {
		notFound()
		return
	}
	var p pausedSandbox
	if found, err := h.sbPaused.Get(r.Context(), id, &p); err != nil || !found ||
		digAnn(p.Saved, sandbox.AnnotationAutoResume) != "true" {
		notFound()
		return
	}
	proj, err := h.svc.repo.FindByID(r.Context(), p.ProjectID)
	if err != nil || proj == nil {
		notFound()
		return
	}
	c, status, msg := h.e2bCallerFor(r.Context(), nil, proj, p.ServiceID)
	if c == nil {
		httpx.Err(w, status, status, msg)
		return
	}
	// The token of the sandbox's own location first: another location's proxy learns nothing about its tokens.
	if c.es.ID != p.ServiceID || !tokenEq(bearer, c.ss.Config().ProxyWakeToken) {
		httpx.Err(w, http.StatusUnauthorized, http.StatusUnauthorized, "invalid wake token")
		return
	}
	a := sandbox.AccessOf(p.Saved)
	if port == sandbox.EnvdPort {
		if !tokenEq(envdToken, a.EnvdAccessToken) {
			httpx.Err(w, http.StatusForbidden, http.StatusForbidden, "invalid access token")
			return
		}
	} else if a.TrafficAccessToken != "" && !tokenEq(trafficToken, a.TrafficAccessToken) {
		httpx.Err(w, http.StatusForbidden, http.StatusForbidden, "invalid traffic access token")
		return
	}
	// A suspended project or profile keeps the snapshot but is not woken (D9): 403, which the proxy passes on, rather
	// than a retry the client would repeat for as long as the suspension lasts.
	if err := h.sandboxBillingGate(r.Context(), proj); err != nil {
		slog.Info("e2b wake refused", "sandbox", id, "project", proj.ID, "err", err)
		httpx.Err(w, http.StatusForbidden, http.StatusForbidden, "this sandbox cannot be resumed: its project is suspended")
		return
	}
	timeout := 300
	if t, err := strconv.Atoi(digAnn(p.Saved, sandbox.AnnotationTimeoutSeconds)); err == nil && t > 0 {
		timeout = t
	}
	if limit := c.ss.Config().WithDefaults().Limits.MaxTimeoutSeconds; limit > 0 && timeout > limit {
		timeout = limit
	}
	ctx, cancel := context.WithTimeout(r.Context(), e2bWakeLimit)
	defer cancel()
	l := slog.With("sandbox", id, "project", p.ProjectID, "port", port)
	if _, err := h.resumePaused(ctx, c, &p, timeout); err != nil {
		status, msg := e2bError(err)
		l.Warn("e2b wake failed", "status", status, "err", err)
		httpx.Err(w, status, status, msg)
		return
	}
	l.Info("e2b wake: resumed")
	httpx.OK(w, map[string]any{"sandboxID": id, "state": "running"})
}

func tokenEq(got, want string) bool {
	return want != "" && subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

func digAnn(obj map[string]any, key string) string {
	md, _ := obj["metadata"].(map[string]any)
	ann, _ := md["annotations"].(map[string]any)
	v, _ := ann[key].(string)
	return v
}
