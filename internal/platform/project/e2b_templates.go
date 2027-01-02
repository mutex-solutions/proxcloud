package project

// e2b_templates.go — custom templates (SB6b): the v3 build flow of the E2B SDKs and CLI (docs/managed-sandbox.md §7).
//
//	POST /v3/templates                                {name, tags, cpuCount, memoryMB} → template + build ids
//	GET  /templates/{id}/files/{hash}                 is this COPY context uploaded? else an upload URL
//	PUT  /templates/{id}/files/{hash}/upload          the SDK uploads the context tar (no API key: a signed URL)
//	POST /v2/templates/{id}/builds/{buildID}          steps → Dockerfile → build pod (sandbox.StartBuild)
//	GET  /templates/{id}/builds/{buildID}/status      state + logs (logsOffset)
//	GET|DELETE /templates/{id}, GET /templates/{id}/tags, POST|DELETE /templates/tags
//
// Contexts live in the provider's build bucket (config.sandbox.buildStorage). The portal streams uploads into it, so the
// bucket's keys never leave the portal and the bucket need not be reachable from the internet; build pods fetch their
// contexts with presigned GETs (the nodes reach the bucket, not the portal). Images go to the template registry as
// <templateRegistry>/<project>/<template>:<build> with the project's own build account, and sandboxes pin them by digest.
// Ported from the earlier implementation (EE); snapshots (pause, fork) are records here too (e2b_snapshots.go).

import (
	"bytes"
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	awsv2 "github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/registrypins"
)

const (
	maxTemplatesPerProject = 20
	maxConcurrentBuilds    = 2
	maxContextBytes        = 2 << 30 // per COPY context upload
	// maxProjectContextBytes caps all of a project's contexts, stored or being uploaded: they share the object store with
	// the registry's blobs. Over it, contexts older than contextEvictAge go first, oldest first.
	maxProjectContextBytes = 10 << 30
	// maxContextUploads is how many contexts a project may upload at once: each holds a buffer of contextPartSize. The
	// SDKs send every COPY step of a template at the same time.
	maxContextUploads = 16
	contextUploadTTL  = time.Hour // an upload has to start within it
	// contextUploadTime is how long one context upload may take. It holds its share of the project's cap for as long,
	// also when the replica that serves it is gone.
	contextUploadTime        = 2 * time.Hour
	contextLockWait          = 30 * time.Second                      // for the project's other uploads to be checked
	contextLockRetry         = 150 * time.Millisecond                // between two tries of that lock
	contextBudgetTime        = 30 * time.Second                      // for the listing and the deletes under that lock
	contextEvictAge          = sandbox.BuildTimeout + 10*time.Minute // a presigned fetch URL's lifetime
	maxStoredLogLines        = 8000
	maxStoredLogBytes        = 512 << 10
	buildCaptureRetry        = 30 * time.Second
	buildCaptureGrace        = 10 * time.Minute
	templateMutationTimeout  = 15 * time.Second
	buildLaunchTimeout       = 30 * time.Second
	buildLaunchGrace         = buildLaunchTimeout + 15*time.Second
	buildCompensationTimeout = 15 * time.Second
	keptBuilds               = 10
	buildPodGrace            = 2 * time.Minute // a finished build pod outlives one charge tick
	defaultBaseImage         = "e2bdev/base:latest"
	// contextPartSize: a context up to this size is one PUT, a larger one a multipart upload in parts of this size.
	contextPartSize = 16 << 20
)

// SetSandboxTemplates wires the sandbox_templates collection (nil = custom templates off).
func (h *Handler) SetSandboxTemplates(s *pgdoc.Store) { h.sbTemplates = s }

type templateBuild struct {
	Import          *templateImport        `json:"import,omitempty"`
	BuildResources  sandbox.BuildResources `json:"buildResources,omitempty"`
	Diagnostics     *buildDiagnostics      `json:"diagnostics,omitempty"`
	LaunchStartedAt *time.Time             `json:"launchStartedAt,omitempty"`
	CancelRequested bool                   `json:"cancelRequested,omitempty"`
	WorkerGone      bool                   `json:"workerGone,omitempty"` // no worker can run any more; no proof about image pins
	BuildID         string                 `json:"buildID"`
	Status          string                 `json:"status"`
	From            string                 `json:"from,omitempty"`
	Image           string                 `json:"image,omitempty"` // ref@digest once ready
	StartCmd        string                 `json:"startCmd,omitempty"`
	ReadyCmd        string                 `json:"readyCmd,omitempty"`
	User            string                 `json:"user,omitempty"`
	Workdir         string                 `json:"workdir,omitempty"`
	// StartAsRoot: the start command runs as root (inherited from a parent such as code-interpreter-v1 whose server
	// needs it).
	StartAsRoot bool                    `json:"startAsRoot,omitempty"`
	Reason      string                  `json:"reason,omitempty"`
	Step        string                  `json:"step,omitempty"`
	Tags        []string                `json:"tags,omitempty"` // assigned when the build becomes ready
	Logs        []string                `json:"logs,omitempty"` // kept once the build pod is gone
	CreatedAt   *time.Time              `json:"createdAt,omitempty"`
	FinishedAt  *time.Time              `json:"finishedAt,omitempty"`
	SizeBytes   int64                   `json:"sizeBytes,omitempty"` // a snapshot's layer as captured (billed while ready)
	Registry    *buildRegistryOperation `json:"registryOperation,omitempty"`
	// Size is that of the sandbox a snapshot was taken from: the template takes it once this build is ready, so a
	// failed one leaves the snapshot before it as it was.
	Size *snapshotSize `json:"size,omitempty"`
}

type snapshotSize struct {
	CPU       int                 `json:"cpu"`
	MemoryGiB int                 `json:"memoryGiB"`
	GPU       *sandbox.GPURequest `json:"gpu,omitempty"`
}

type sandboxTemplateDoc struct {
	ManagedImport bool              `json:"managedImport,omitempty"`
	ManagedBuild  bool              `json:"managedBuild,omitempty"`
	ID            string            `json:"id"`
	ProjectID     string            `json:"projectId"`
	ServiceID     string            `json:"serviceId,omitempty"` // the sandbox provider it is on (sandbox_location.go)
	Name          string            `json:"name"`
	Aliases       []string          `json:"aliases,omitempty"`
	CPU           int               `json:"cpu"`
	MemoryGiB     int               `json:"memoryGiB"`
	Tags          map[string]string `json:"tags"`                // tag → buildID
	UploadKey     string            `json:"uploadKey,omitempty"` // signs upload URLs, made for the first one; never answered
	Builds        []templateBuild   `json:"builds"`
	RetiredBuilds []templateBuild   `json:"retiredBuilds,omitempty"`
	// Compact durable identities survive receipt cleanup: a stale pre-prepare
	// snapshot must never recreate a retired build ID with a fresh operation.
	RetiredBuildIDs map[string]string `json:"retiredBuildIDs,omitempty"`
	Deleting        bool              `json:"deleting,omitempty"`
	// StagedLayers are the builds of a snapshot whose layer the build bucket may hold, from before the capture until
	// dropLayer deleted it. Each counts as a build slot for the next snapshot, also when its build is over.
	StagedLayers []string `json:"stagedLayers,omitempty"`
	// Kind "snapshot": a sandbox's filesystem (e2b_snapshots.go), taken from SourceSandbox. Internal: a pause's or a
	// fork's snapshot, hidden from the template lists and from their limit.
	Kind          string              `json:"kind,omitempty"`
	Internal      bool                `json:"internal,omitempty"`
	SourceSandbox string              `json:"sourceSandbox,omitempty"`
	GPU           *sandbox.GPURequest `json:"gpu,omitempty"`
	// ForkUntil: a fork's snapshot, which a fork of the same sandbox in the same project reuses until then (the first
	// fork answered 503 while the image was assembled); job sandboxBuildSync drops it after then if no fork took it.
	ForkUntil *time.Time `json:"forkUntil,omitempty"`
	CreatedAt *time.Time `json:"createdAt"`
	UpdatedAt *time.Time `json:"updatedAt"`
}

func (t *sandboxTemplateDoc) build(id string) *templateBuild {
	for i := range t.Builds {
		if t.Builds[i].BuildID == id {
			return &t.Builds[i]
		}
	}
	return nil
}

// newToken is n random bytes in hex (crypto/rand does not fail on supported platforms).
func newToken(n int) string {
	s, _ := randomHex(n)
	return s
}

// newTemplateID is E2B-shaped: 20 lowercase alphanumerics.
func newTemplateID() string { return newToken(10) }

var templateTagRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)

func (h *Handler) templatesOn(w http.ResponseWriter) bool {
	if h.sbTemplates == nil {
		e2bErr(w, http.StatusNotImplemented, "custom templates are not available")
		return false
	}
	return true
}

// The console shows the same public reason as the matching SDK refusal. These are
// configuration checks, not a reservation or a replacement for the usage gates.
type templateReason struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func (c *e2bCaller) templatesOff() *templateReason {
	if c.es.IsDisabled() {
		return &templateReason{"provider_disabled", errLocationOff.Msg}
	}
	if c.ss.Config().TemplateRegistry == "" {
		return &templateReason{"templates_off", "Your operator has not switched on custom templates at this location. Built-in templates work."}
	}
	return nil
}

const managedCopyUnavailable = "COPY and file uploads are not supported here. Use RUN steps without files."

var managedBuildsOff = &templateReason{"managed_builds_off", "RUN builds are off or not ready for this project. The operator must apply the build setting, and both services must be attached in this location."}

var buildStorageMissing = &templateReason{"build_storage", "Build storage is not configured at this location. Ask your operator to set it up."}

func (h *Handler) buildReason(ctx context.Context, c *e2bCaller) *templateReason {
	if reason := c.templatesOff(); reason != nil {
		return reason
	}
	cfg := c.ss.Config()
	if cfg.Import.Managed {
		if _, err := h.managedBuildRegistry(ctx, c); err != nil {
			return managedBuildsOff
		}
		return nil
	}
	if _, err := h.buildPinStore(cfg); err != nil {
		return &templateReason{"build_registry", "The template registry setting is invalid. Ask your operator to check it."}
	}
	// Keep the existing build prerequisites. Only COPY and named snapshots sign storage requests.
	if !buildsOn(cfg) || cfg.BuildStorage.AccessKey == "" {
		return buildStorageMissing
	}
	return nil
}

// buildsOn: this location can build (a template registry and a build bucket).
func buildsOn(cfg sandbox.Config) bool {
	return !cfg.Import.Managed && cfg.TemplateRegistry != "" && cfg.BuildStorage.Bucket != "" && cfg.BuildStorage.Endpoint != ""
}

// loadTemplate finds a template by id, name or alias among the records of (ofLocation: a name is one location's).
func (h *Handler) loadTemplate(ctx context.Context, of pgdoc.M, idOrName string) (*sandboxTemplateDoc, error) {
	var t sandboxTemplateDoc
	found, err := h.sbTemplates.FindOne(ctx, templateNamed(of, idOrName), &t)
	if err != nil || !found {
		return nil, err
	}
	return &t, nil
}

func templateNamed(of pgdoc.M, idOrName string) pgdoc.M {
	of = maps.Clone(of)
	of["$and"] = []pgdoc.M{{"$or": []pgdoc.M{{"_id": idOrName}, {"name": idOrName}, {"aliases": pgdoc.M{"$contains": idOrName}}}}}
	return of
}

func (h *Handler) saveTemplate(ctx context.Context, t *sandboxTemplateDoc) error {
	return h.sbTemplates.DB().WithTx(ctx, func(tc context.Context) error {
		var cur sandboxTemplateDoc
		found, err := h.sbTemplates.GetForUpdate(tc, t.ID, &cur)
		if err != nil {
			return err
		}
		if found {
			if cur.Deleting {
				return errBuildPinState
			}
			mergeConcurrent(t, &cur)
			t.Aliases, t.UploadKey = cur.Aliases, cur.UploadKey
		}
		now := time.Now().UTC()
		t.UpdatedAt = &now
		trimBuilds(t)
		_, err = h.sbTemplates.Replace(tc, t.ID, t)
		return err
	})
}

// trimBuilds bounds only cleaned failed history that no tag or active operation
// references. Successful artifacts, waiting contexts and in-flight operations are
// durable roots until explicit reference-aware history deletion exists. Retired
// identities and pin tombstones survive trimming; no physical pruning is enabled.
func trimBuilds(t *sandboxTemplateDoc) {
	keep := map[string]bool{}
	for _, id := range t.Tags {
		keep[id] = true
	}
	drop := len(t.Builds) - keptBuilds
	out := t.Builds[:0]
	for _, b := range t.Builds { // oldest first (mergeConcurrent sorts by createdAt)
		if drop > 0 && !keep[b.BuildID] && b.Import == nil && b.Status == sandbox.BuildError && !buildNeedsSync(&b) && !buildPinActive(b) {
			t.rememberRetiredBuild(b)
			if b.Registry != nil {
				t.RetiredBuilds = append(t.RetiredBuilds, b)
			}
			drop--
			continue
		}
		out = append(out, b)
	}
	t.Builds = out
}

func (t *sandboxTemplateDoc) rememberRetiredBuild(b templateBuild) {
	if t.RetiredBuildIDs == nil {
		t.RetiredBuildIDs = map[string]string{}
	}
	generation := ""
	if b.Registry != nil {
		generation = b.Registry.Operation.Generation
	}
	t.RetiredBuildIDs[b.BuildID] = generation
}

// mergeConcurrent folds what others saved since t was read into t, so a request writing back its copy cannot undo
// them: a build finished meanwhile stays finished (with the tags its result set), and a build added meanwhile stays.
// Builds are never removed except by trimming.
func mergeConcurrent(t, cur *sandboxTemplateDoc) {
	t.Deleting = cur.Deleting
	t.ManagedBuild = t.ManagedBuild || cur.ManagedBuild
	t.Aliases = append([]string(nil), cur.Aliases...)
	t.ServiceID = cmp.Or(cur.ServiceID, t.ServiceID) // stamped meanwhile (StampSandboxRecords)
	t.StagedLayers = cur.StagedLayers
	t.RetiredBuilds = cur.RetiredBuilds
	t.RetiredBuildIDs = cur.RetiredBuildIDs
	for _, b := range cur.RetiredBuilds {
		t.rememberRetiredBuild(b)
	}
	// A stale request cannot resurrect a generation already trimmed or retired;
	// only fresh waiting builds without a registry operation may be appended.
	live := t.Builds[:0]
	for _, b := range t.Builds {
		_, retired := t.RetiredBuildIDs[b.BuildID]
		if retired || b.Registry != nil && cur.build(b.BuildID) == nil {
			continue
		}
		live = append(live, b)
	}
	t.Builds = live
	if t.Tags == nil {
		t.Tags = map[string]string{}
	}
	// A snapshot has the size of its newest ready build (finishSnapshot), so a copy read before that build finished has the
	// old one. Only a request that adds a build brings a size of its own, and never a GPU.
	if cur.Kind == "snapshot" {
		t.GPU = cur.GPU
		if !slices.ContainsFunc(t.Builds, func(b templateBuild) bool { return cur.build(b.BuildID) == nil }) {
			t.CPU, t.MemoryGiB = cur.CPU, cur.MemoryGiB
		}
	}
	takeTags := func(cb *templateBuild) {
		for tg, id := range cur.Tags {
			if id == cb.BuildID {
				t.Tags[tg] = id
			}
		}
	}
	finished := func(b *templateBuild) bool { return b.Status == sandbox.BuildReady || b.Status == sandbox.BuildError }
	for i := range t.Builds {
		b := &t.Builds[i]
		if cb := cur.build(b.BuildID); cb != nil && cb.Diagnostics != nil && (b.Diagnostics == nil || cb.Diagnostics.Revision > b.Diagnostics.Revision) {
			b.Diagnostics, b.Logs = cb.Diagnostics, cb.Logs
		}
		if cb := cur.build(b.BuildID); cb != nil && cb.Import != nil && cb.Import.Registry != nil {
			diagnostics, logs := b.Diagnostics, b.Logs
			*b = *cb // only the dedicated import CAS writer changes its immutable operation
			if diagnostics != nil && (b.Diagnostics == nil || diagnostics.Revision > b.Diagnostics.Revision) {
				b.Diagnostics, b.Logs = diagnostics, logs
			}
			continue
		}
		if cb := cur.build(b.BuildID); cb != nil && cb.Registry != nil {
			// Only registry-specific CAS writers may change a frozen operation;
			// stale generic saves retain a newly completed result/tag, while
			// deliberate edits to an already READY tag remain authoritative.
			wasFinished := finished(b)
			diagnostics, logs := b.Diagnostics, b.Logs
			*b = *cb
			if diagnostics != nil && (b.Diagnostics == nil || diagnostics.Revision > b.Diagnostics.Revision) {
				b.Diagnostics, b.Logs = diagnostics, logs
			}
			if !wasFinished && cb.Status == sandbox.BuildReady {
				takeTags(cb)
			}
			continue
		}
		if finished(b) {
			continue
		}
		if cb := cur.build(b.BuildID); cb != nil && finished(cb) {
			*b = *cb
			if cb.Status == sandbox.BuildReady {
				takeTags(cb)
			}
		}
	}
	for _, cb := range cur.Builds {
		if t.build(cb.BuildID) == nil {
			t.Builds = append(t.Builds, cb)
			takeTags(&cb)
		}
	}
	sort.SliceStable(t.Builds, func(i, j int) bool {
		a, b := t.Builds[i].CreatedAt, t.Builds[j].CreatedAt
		return a != nil && b != nil && a.Before(*b)
	})
}

// ---- POST /v3/templates ------------------------------------------------------------------------

func (h *Handler) e2bTemplateRequest(w http.ResponseWriter, r *http.Request) {
	c := e2bFrom(r)
	if !h.templatesOn(w) {
		return
	}
	if c.ss.Config().Import.Managed {
		// The request holds the project name lock. Order its reservation
		// with a concurrent opt-out, just as for launch.
		if err := h.sbTemplates.DB().LockXact(r.Context(), "platform-run:"+c.es.OwningInstallation()); err != nil {
			e2bFail(w, err)
			return
		}
	}
	if reason := h.buildReason(r.Context(), c); reason != nil {
		e2bErr(w, http.StatusServiceUnavailable, reason.Message)
		return
	}
	var b struct {
		Name     string   `json:"name"`
		Alias    string   `json:"alias"`
		Tags     []string `json:"tags"`
		CPUCount int      `json:"cpuCount"`
		MemoryMB int      `json:"memoryMB"`
		sandbox.BuildResources
	}
	if !decodeE2B(w, r, &b) {
		return
	}
	name, tags := splitNameTag(firstNonEmpty(b.Name, b.Alias))
	if tags != "" {
		b.Tags = append(b.Tags, tags)
	}
	if !templateTagRe.MatchString(name) {
		e2bErr(w, http.StatusBadRequest, "name must be 1-63 lowercase letters, digits, '.', '_' or '-'")
		return
	}
	if _, builtin := c.ss.Config().Templates[name]; builtin {
		e2bErr(w, http.StatusConflict, fmt.Sprintf("%q is a built-in template name", name))
		return
	}
	for _, tg := range b.Tags {
		if !templateTagRe.MatchString(tg) {
			e2bErr(w, http.StatusBadRequest, fmt.Sprintf("invalid tag %q", tg))
			return
		}
	}
	lim := c.ss.Config().WithDefaults().Limits
	cpu, mem := templateSize(b.CPUCount, b.MemoryMB)
	if cpu > lim.MaxCPU || mem > lim.MaxMemoryGiB {
		e2bErr(w, http.StatusBadRequest, fmt.Sprintf("cpuCount must be at most %d and memoryMB at most %d", lim.MaxCPU, lim.MaxMemoryGiB*1024))
		return
	}

	buildResources, err := c.ss.Config().BuilderResources(b.BuildResources)
	if err != nil {
		e2bErr(w, http.StatusBadRequest, err.Error())
		return
	}
	ctx := r.Context()
	t, err := h.loadTemplate(ctx, c.templates(), name)
	if err != nil {
		e2bFail(w, err)
		return
	}
	now := time.Now().UTC()
	if t != nil && (t.Deleting || t.ID == name && t.Name != name || len(t.Builds) > 0 && t.Builds[0].Import != nil) {
		e2bErr(w, http.StatusConflict, "template identity or immutable import settings cannot be overwritten")
		return
	}
	if t == nil {
		n, err := h.sbTemplates.Count(ctx, c.visibleTemplates())
		if err != nil {
			e2bFail(w, err)
			return
		}
		if n >= maxTemplatesPerProject {
			e2bErr(w, http.StatusTooManyRequests, fmt.Sprintf("at most %d templates per project in one sandbox location", maxTemplatesPerProject))
			return
		}
		t = &sandboxTemplateDoc{ID: newTemplateID(), ProjectID: c.proj.ID, ServiceID: c.es.ID, Name: name, Tags: map[string]string{}, CreatedAt: &now}
		if _, err := h.sbTemplates.InsertOne(ctx, pgdoc.M{"_id": t.ID, "projectId": t.ProjectID, "name": name}); err != nil {
			e2bFail(w, err)
			return
		}
	}
	t.CPU, t.MemoryGiB = cpu, mem
	if c.ss.Config().Import.Managed {
		t.ManagedBuild = true
	}
	if len(b.Tags) == 0 {
		b.Tags = []string{"default"}
	}
	bl := templateBuild{BuildID: uuid.NewString(), Status: sandbox.BuildWaiting, Tags: b.Tags, CreatedAt: &now, BuildResources: buildResources}
	t.Builds = append(t.Builds, bl)
	if err := h.saveTemplate(ctx, t); err != nil {
		e2bFail(w, err)
		return
	}
	e2bJSON(w, http.StatusAccepted, map[string]any{
		"templateID": t.ID, "buildID": bl.BuildID, "public": false,
		"names": t.names(), "aliases": t.names(), "tags": b.Tags,
	})
}

// templateSize is the template's default sandbox size (and its build's): what the caller asked for, memory rounded up
// to whole GiB, 2 vCPU / 2 GiB when not given.
func templateSize(cpuCount, memoryMB int) (cpu, memGiB int) {
	cpu, memGiB = 2, 2
	if cpuCount > 0 {
		cpu = cpuCount
	}
	if memoryMB > 0 {
		memGiB = (memoryMB + 1023) / 1024
	}
	return cpu, memGiB
}

func splitNameTag(s string) (string, string) {
	name, tag, _ := strings.Cut(strings.TrimSpace(s), ":")
	return name, tag
}

func firstNonEmpty(a ...string) string {
	for _, s := range a {
		if s != "" {
			return s
		}
	}
	return ""
}

// ---- contexts (S3) -----------------------------------------------------------------------------

type buildStore struct {
	client  *s3.Client // the portal's endpoint
	presign *s3.PresignClient
	bucket  string
}

func s3Client(endpoint, region, access, secret string) *s3.Client {
	if region == "" {
		region = "us-east-1"
	}
	return s3.New(s3.Options{
		Region:       region,
		Credentials:  credentials.NewStaticCredentialsProvider(access, secret, ""),
		BaseEndpoint: awsv2.String(endpoint),
		UsePathStyle: true,
		// No default CRC trailers (aws-chunked): RustFS and RGW are asked for plain requests.
		RequestChecksumCalculation: awsv2.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: awsv2.ResponseChecksumValidationWhenRequired,
	})
}

func buildStorageConfigured(b sandbox.BuildStorage) bool {
	return b.Endpoint != "" && b.Bucket != "" && b.AccessKey != "" && b.SecretKey != ""
}

// buildStorage is the provider's build bucket (nil error only when it is configured).
func buildStorage(cfg sandbox.Config) (*buildStore, error) {
	b := cfg.BuildStorage
	if !buildStorageConfigured(b) {
		return nil, errors.New("sandbox build storage is not configured")
	}
	pod := b.PodEndpoint
	if pod == "" {
		pod = b.Endpoint
	}
	return &buildStore{
		client:  s3Client(b.Endpoint, b.Region, b.AccessKey, b.SecretKey),
		presign: s3.NewPresignClient(s3Client(pod, b.Region, b.AccessKey, b.SecretKey)),
		bucket:  b.Bucket,
	}, nil
}

func contextKey(projectID, templateID, hash string) string {
	return projectID + "/" + templateID + "/" + hash + ".tar"
}

func (bs *buildStore) exists(ctx context.Context, key string) bool {
	_, err := bs.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: &bs.bucket, Key: &key})
	return err == nil
}

// unsignedPayload: the body's SHA-256 is not computed or sent (x-amz-content-sha256: UNSIGNED-PAYLOAD), so a part is
// sent as it is read. RustFS and RGW both accept it (docs/managed-sandbox.md §7.6).
var unsignedPayload = s3.WithAPIOptions(v4.SwapComputePayloadSHA256ForUnsignedPayloadMiddleware)

// put stores a context: one PUT when it fits in one part, else a multipart upload (a context may be 2 GiB and is
// read once, as it arrives). A failed multipart upload is aborted, so no parts are left in the bucket.
func (bs *buildStore) put(ctx context.Context, key string, body io.Reader) error {
	buf := make([]byte, contextPartSize)
	n, err := io.ReadFull(body, buf)
	if err == io.EOF || err == io.ErrUnexpectedEOF {
		_, err = bs.client.PutObject(ctx, &s3.PutObjectInput{Bucket: &bs.bucket, Key: &key, Body: bytes.NewReader(buf[:n]),
			ContentLength: awsv2.Int64(int64(n))}, unsignedPayload)
		return err
	}
	if err != nil {
		return err
	}
	up, err := bs.client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: &bs.bucket, Key: &key})
	if err != nil {
		return err
	}
	abort := func(cause error) error {
		_, _ = bs.client.AbortMultipartUpload(context.WithoutCancel(ctx), &s3.AbortMultipartUploadInput{Bucket: &bs.bucket, Key: &key, UploadId: up.UploadId})
		return cause
	}
	var parts []s3types.CompletedPart
	for num := int32(1); n > 0; num++ {
		p, err := bs.client.UploadPart(ctx, &s3.UploadPartInput{Bucket: &bs.bucket, Key: &key, UploadId: up.UploadId, PartNumber: awsv2.Int32(num),
			Body: bytes.NewReader(buf[:n]), ContentLength: awsv2.Int64(int64(n))}, unsignedPayload)
		if err != nil {
			return abort(err)
		}
		parts = append(parts, s3types.CompletedPart{ETag: p.ETag, PartNumber: awsv2.Int32(num)})
		if n, err = io.ReadFull(body, buf); err != nil && err != io.EOF && err != io.ErrUnexpectedEOF {
			return abort(err)
		}
	}
	_, err = bs.client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{Bucket: &bs.bucket, Key: &key, UploadId: up.UploadId,
		MultipartUpload: &s3types.CompletedMultipartUpload{Parts: parts}})
	if err != nil {
		return abort(err)
	}
	return nil
}

// fetchURL is a presigned GET of a context for the build pod (it outlives the build's deadline).
func (bs *buildStore) fetchURL(ctx context.Context, key string) (string, error) {
	req, err := bs.presign.PresignGetObject(ctx, &s3.GetObjectInput{Bucket: &bs.bucket, Key: &key}, s3.WithPresignExpires(sandbox.BuildTimeout+10*time.Minute))
	if err != nil {
		return "", err
	}
	return req.URL, nil
}

// contextBudget is how many bytes the next upload of the project may store (at most maxContextBytes). Over the
// project's cap it first deletes the project's contexts older than contextEvictAge, oldest first, until want bytes
// (maxContextBytes when unknown) fit. held is what the uploads in progress may still store: the listing does not show
// them. reserveContext holds the project's lock around it.
func (bs *buildStore) contextBudget(ctx context.Context, projectID string, want, held int64) (int64, error) {
	if want <= 0 || want > maxContextBytes {
		want = maxContextBytes
	}
	prefix := projectID + "/"
	var objs []s3types.Object
	used := held
	p := s3.NewListObjectsV2Paginator(bs.client, &s3.ListObjectsV2Input{Bucket: &bs.bucket, Prefix: &prefix})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return 0, err
		}
		for _, o := range page.Contents {
			objs = append(objs, o)
			used += awsv2.ToInt64(o.Size)
		}
	}
	sort.Slice(objs, func(i, j int) bool {
		return awsv2.ToTime(objs[i].LastModified).Before(awsv2.ToTime(objs[j].LastModified))
	})
	for _, o := range objs {
		if maxProjectContextBytes-used >= want || time.Since(awsv2.ToTime(o.LastModified)) < contextEvictAge {
			break
		}
		if _, err := bs.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &bs.bucket, Key: o.Key}); err != nil {
			return 0, err
		}
		used -= awsv2.ToInt64(o.Size)
	}
	return min(int64(maxContextBytes), maxProjectContextBytes-used), nil
}

// contextUploads is the table of the context uploads in progress.
const contextUploads = "sandbox_context_uploads"

// contextUpload is one upload in progress: the bytes it may store count for its project until it ends, at Until at the
// latest.
type contextUpload struct {
	ID         string    `json:"id,omitempty"`
	ProjectID  string    `json:"projectId"`
	TemplateID string    `json:"templateId"`
	Bytes      int64     `json:"bytes"`
	Until      time.Time `json:"until"`
}

// errTemplateDeleting: a context stored now would outlive its template.
var errTemplateDeleting = e2bStatusErr{http.StatusConflict, "the template is being deleted"}

// errTooManyContexts: the project has maxContextUploads uploads in progress.
var errTooManyContexts = fmt.Errorf("the project already uploads %d build contexts; wait until one has ended", maxContextUploads)

// reserveContext takes want bytes (0 or less = unknown: all that one context may still have) out of the project's cap
// for an upload, or returns nil when they do not fit. The caller stores nothing after Until and then calls
// releaseContext. A template that is being deleted takes no upload. Uploads of one project are checked one after
// another; one that waits its turn holds no database session, so that many of them leave the lock sessions to other work.
func (h *Handler) reserveContext(ctx context.Context, bs *buildStore, projectID, templateID string, want int64) (*contextUpload, error) {
	db := h.sbTemplates.DB()
	uploads := db.C(contextUploads)
	var out *contextUpload
	checked := false
	check := func(ctx context.Context) error {
		checked = true
		now := time.Now().UTC()
		if _, err := uploads.DeleteMany(ctx, pgdoc.M{"projectId": projectID, "until": pgdoc.M{"$lte": now}}); err != nil {
			return err
		}
		var live []contextUpload
		if err := uploads.Find(ctx, pgdoc.M{"projectId": projectID}, &live); err != nil {
			return err
		}
		if len(live) >= maxContextUploads {
			return errTooManyContexts
		}
		var held int64
		for _, u := range live {
			held += u.Bytes
		}
		listing, cancel := context.WithTimeout(ctx, contextBudgetTime)
		defer cancel()
		limit, err := bs.contextBudget(listing, projectID, want, held)
		if err != nil || limit <= 0 || want > limit {
			return err
		}
		if want > 0 {
			limit = want
		}
		up := &contextUpload{ProjectID: projectID, TemplateID: templateID, Bytes: limit, Until: now.Add(contextUploadTime)}
		// The template's row is locked, as freezeTemplateDeletion does: its deletion sees this upload, or this sees the deletion.
		err = db.WithTx(ctx, func(tc context.Context) error {
			var t sandboxTemplateDoc
			if found, err := h.sbTemplates.GetForUpdate(tc, templateID, &t); err != nil {
				return err
			} else if !found || t.Deleting {
				return errTemplateDeleting
			}
			up.ID, err = uploads.InsertOne(tc, up)
			return err
		})
		if err == nil {
			out = up
		}
		return err
	}
	for deadline := time.Now().Add(contextLockWait); ; {
		// An error before the check ran is a lock session that was not free in time: other work holds them all for now.
		err := db.WithTryAdvisoryLock(ctx, "sandbox-context:"+projectID, check)
		if checked {
			return out, err
		}
		if time.Now().After(deadline) {
			return nil, cmp.Or(err, errors.New("the project's other context uploads are still being checked"))
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(contextLockRetry):
		}
	}
}

// releaseContext ends a reservation, whether the upload was stored (the listing counts it now) or not.
func (h *Handler) releaseContext(ctx context.Context, up *contextUpload) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	if _, err := h.sbTemplates.DB().C(contextUploads).DeleteByID(ctx, up.ID); err != nil {
		slog.Warn("e2b: release a context upload", "project", up.ProjectID, "until", up.Until, "err", err)
	}
}

// deletePrefix removes a template's contexts, each page of the listing before the next is read: what ends it early, an
// error or the end of ctx, leaves less for the next try. A bucket that is not there holds none.
func (bs *buildStore) deletePrefix(ctx context.Context, prefix string) error {
	var failed error
	p := s3.NewListObjectsV2Paginator(bs.client, &s3.ListObjectsV2Input{Bucket: &bs.bucket, Prefix: &prefix})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		var gone *s3types.NoSuchBucket
		if errors.As(err, &gone) {
			return nil
		}
		if err != nil {
			return errors.Join(failed, fmt.Errorf("list template contexts: %w", err))
		}
		for _, o := range page.Contents {
			if _, err := bs.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &bs.bucket, Key: o.Key}); err != nil && failed == nil {
				failed = fmt.Errorf("delete template context %s: %w", awsv2.ToString(o.Key), err)
			}
			if err := ctx.Err(); err != nil {
				return errors.Join(failed, err)
			}
		}
	}
	return failed
}

var filesHashRe = regexp.MustCompile(`^[a-zA-Z0-9_-]{8,128}$`)

// GET /templates/{templateID}/files/{hash}
func (h *Handler) e2bTemplateFile(w http.ResponseWriter, r *http.Request) {
	c := e2bFrom(r)
	if c.readOnly { // This endpoint can return a context upload credential.
		e2bErr(w, http.StatusForbidden, sandboxKeyReadOnly)
		return
	}
	if !h.templatesOn(w) {
		return
	}
	t, err := h.loadTemplate(r.Context(), c.templates(), chi.URLParam(r, "templateID"))
	if err != nil || t == nil {
		e2bErr(w, http.StatusNotFound, "template not found")
		return
	}
	if t.Deleting {
		e2bFail(w, errTemplateDeleting)
		return
	}
	hash := chi.URLParam(r, "hash")
	if !filesHashRe.MatchString(hash) {
		e2bErr(w, http.StatusBadRequest, "invalid files hash")
		return
	}
	// Stored contexts are usage: a suspended project gets no upload URL.
	if err := h.sandboxUsageGate(r.Context(), c.proj, c.es); err != nil {
		e2bFail(w, err)
		return
	}
	if c.ss.Config().Import.Managed {
		e2bErr(w, http.StatusServiceUnavailable, managedCopyUnavailable)
		return
	}
	bs, err := buildStorage(c.ss.Config())
	if err != nil {
		e2bErr(w, http.StatusServiceUnavailable, buildStorageMissing.Message)
		return
	}
	if bs.exists(r.Context(), contextKey(t.ProjectID, t.ID, hash)) {
		e2bJSON(w, http.StatusCreated, map[string]any{"present": true})
		return
	}
	if t.UploadKey == "" { // two first calls at once: one key is stored, both sign with it
		_, err := h.sbTemplates.SetFieldsOne(r.Context(), pgdoc.M{"_id": t.ID, "uploadKey": pgdoc.M{"$exists": false}}, pgdoc.M{"uploadKey": newToken(24)}, nil)
		if err == nil {
			t, err = h.loadTemplate(r.Context(), c.templates(), t.ID)
		}
		if err != nil {
			e2bFail(w, err)
			return
		}
		if t == nil {
			e2bErr(w, http.StatusNotFound, "template not found")
			return
		}
	}
	expires := time.Now().Add(contextUploadTTL).Unix()
	url := fmt.Sprintf("%s/e2b/templates/%s/files/%s/upload?expires=%d&token=%s", h.publicBase(r), t.ID, hash, expires, uploadSignature(t, hash, expires))
	w.Header().Set("Cache-Control", "no-store")
	e2bJSON(w, http.StatusCreated, map[string]any{"present": false, "url": url})
}

// uploadSignature is the token of an upload URL: good for one context of the template until expires. The template's
// UploadKey never leaves the API. The older field uploadToken did, inside upload URLs: it signs nothing.
func uploadSignature(t *sandboxTemplateDoc, hash string, expires int64) string {
	m := hmac.New(sha256.New, []byte(t.UploadKey))
	fmt.Fprintf(m, "%s/%s/%d", t.ID, hash, expires)
	return hex.EncodeToString(m.Sum(nil))
}

// publicBase is where callers reach this API: the configured self URL, else the request's own host.
func (h *Handler) publicBase(r *http.Request) string {
	if h.apiBaseURL != "" {
		return strings.TrimRight(h.apiBaseURL, "/")
	}
	scheme := "http"
	if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

// templateService is the sandbox service a template is on (the upload route has no caller), after the same usage gate as
// a build: the upload URL outlives a suspension.
func (h *Handler) templateService(ctx context.Context, t *sandboxTemplateDoc) (*sandbox.Service, error) {
	p, err := h.svc.repo.FindByID(ctx, t.ProjectID)
	if err != nil || p == nil {
		return nil, errors.New("project not found")
	}
	svcID := t.ServiceID
	if svcID == "" {
		if svcID, err = h.ownerOf(ctx, p, h.sbTemplates, t.ID); err != nil {
			return nil, err
		}
	}
	es, err := h.esSvc.Get(ctx, svcID)
	if err != nil || es == nil || h.sandboxFor == nil {
		return nil, errors.New("sandboxes are not available")
	}
	if err := h.sandboxUsageGate(ctx, p, es); err != nil {
		return nil, err
	}
	return h.sandboxFor(es)
}

// PUT /templates/{templateID}/files/{hash}/upload?expires=&token=
func (h *Handler) e2bTemplateUpload(w http.ResponseWriter, r *http.Request) {
	var t sandboxTemplateDoc
	found := false
	if h.sbTemplates != nil {
		found, _ = h.sbTemplates.Get(r.Context(), chi.URLParam(r, "templateID"), &t)
	}
	hash := chi.URLParam(r, "hash")
	q := r.URL.Query()
	expires, badExpires := strconv.ParseInt(q.Get("expires"), 10, 64)
	if !found || t.UploadKey == "" || badExpires != nil || time.Now().Unix() > expires ||
		subtle.ConstantTimeCompare([]byte(q.Get("token")), []byte(uploadSignature(&t, hash, expires))) != 1 || !filesHashRe.MatchString(hash) {
		e2bErr(w, http.StatusForbidden, "invalid upload URL")
		return
	}
	if r.ContentLength > maxContextBytes {
		e2bErr(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("a build context may be at most %d bytes", maxContextBytes))
		return
	}
	ss, err := h.templateService(r.Context(), &t)
	if err != nil {
		if status, msg := e2bError(err); status != http.StatusInternalServerError && status != http.StatusServiceUnavailable {
			e2bErr(w, status, msg) // the usage gate's refusal
			return
		}
	}
	var bs *buildStore
	if err == nil {
		if ss.Config().Import.Managed {
			e2bErr(w, http.StatusServiceUnavailable, managedCopyUnavailable)
			return
		}
		bs, err = buildStorage(ss.Config())
		if err != nil {
			e2bErr(w, http.StatusServiceUnavailable, buildStorageMissing.Message)
			return
		}
	}
	var up *contextUpload
	if err == nil {
		up, err = h.reserveContext(r.Context(), bs, t.ProjectID, t.ID, r.ContentLength)
	}
	if errors.Is(err, errTemplateDeleting) {
		e2bFail(w, err)
		return
	}
	if errors.Is(err, errTooManyContexts) {
		e2bErr(w, http.StatusTooManyRequests, err.Error())
		return
	}
	if err == nil && up == nil {
		e2bErr(w, http.StatusInsufficientStorage, fmt.Sprintf("the project's build contexts may use at most %d bytes; delete templates you no longer build", maxProjectContextBytes))
		return
	}
	if err == nil {
		defer h.releaseContext(r.Context(), up)
		ctx, cancel := context.WithDeadline(r.Context(), up.Until) // nothing is stored past the reservation
		defer cancel()
		body := &steadyBody{Reader: r.Body, ctl: http.NewResponseController(w)}
		err = bs.put(ctx, contextKey(t.ProjectID, t.ID, hash), &limitedReader{r: body, n: up.Bytes})
		if body.stalled.Load() {
			e2bErr(w, http.StatusRequestTimeout, "the upload sent no data for too long and was stopped; try again")
			return
		}
	}
	if errors.Is(err, errContextTooLarge) {
		e2bErr(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("a build context may be at most %d bytes (and the project's at most %d)", maxContextBytes, maxProjectContextBytes))
		return
	}
	if err != nil {
		slog.Error("e2b: context upload", "template", t.ID, "err", err)
		e2bErr(w, http.StatusServiceUnavailable, "the upload could not be stored")
		return
	}
	w.WriteHeader(http.StatusOK)
}

var errContextTooLarge = errors.New("build context too large")

// limitedReader fails a body longer than n (io.LimitReader would cut it short and store a truncated tar).
type limitedReader struct {
	r io.Reader
	n int64
}

func (l *limitedReader) Read(p []byte) (int, error) {
	if l.n < 0 {
		return 0, errContextTooLarge
	}
	if int64(len(p)) > l.n+1 {
		p = p[:l.n+1]
	}
	n, err := l.r.Read(p)
	l.n -= int64(n)
	if l.n < 0 {
		return n, errContextTooLarge
	}
	return n, err
}

// ---- POST /v2/templates/{templateID}/builds/{buildID} ------------------------------------------

func (h *Handler) e2bTemplateBuild(w http.ResponseWriter, r *http.Request) {
	c := e2bFrom(r)
	if !h.templatesOn(w) {
		return
	}
	ctx := r.Context()
	t, err := h.loadTemplate(ctx, c.templates(), chi.URLParam(r, "templateID"))
	if err != nil || t == nil {
		e2bErr(w, http.StatusNotFound, "template not found")
		return
	}
	bl := t.build(chi.URLParam(r, "buildID"))
	if bl == nil {
		e2bErr(w, http.StatusNotFound, "build not found")
		return
	}
	if bl.Import != nil || bl.Status != sandbox.BuildWaiting || bl.Registry != nil {
		e2bErr(w, http.StatusConflict, "this build has already been started")
		return
	}
	var b struct {
		FromImage         string              `json:"fromImage"`
		FromTemplate      string              `json:"fromTemplate"`
		FromImageRegistry json.RawMessage     `json:"fromImageRegistry"`
		Steps             []sandbox.BuildStep `json:"steps"`
		StartCmd          string              `json:"startCmd"`
		ReadyCmd          string              `json:"readyCmd"`
	}
	if !decodeE2B(w, r, &b) {
		return
	}
	cfg := c.ss.Config()
	if reason := h.buildReason(r.Context(), c); reason != nil {
		e2bErr(w, http.StatusServiceUnavailable, reason.Message)
		return
	}
	if cfg.Import.Managed {
		for _, step := range b.Steps {
			if step.Type == "COPY" || step.FilesHash != "" {
				e2bErr(w, http.StatusBadRequest, managedCopyUnavailable)
				return
			}
		}
	}
	base, err := h.resolveBase(ctx, c, b.FromImage, b.FromTemplate, b.FromImageRegistry)
	if err != nil {
		if errors.Is(err, sandbox.ErrBadBuild) {
			e2bErr(w, http.StatusBadRequest, strings.TrimPrefix(err.Error(), sandbox.ErrBadBuild.Error()+": "))
			return
		}
		e2bFail(w, err)
		return
	}
	// The first selection is only a candidate. Commit pins before rendering or
	// using it; acquisition then reselects the exact parent under row locks.
	pinStore, err := h.acquireBuildPins(ctx, c, t, bl, base, b.FromImage, b.FromTemplate, b.FromImageRegistry)
	if err != nil {
		e2bFail(w, err)
		return
	}
	if pinStore != nil {
		defer func() {
			if bl.Registry != nil && bl.Registry.State == buildPinned {
				h.failBuildBeforeDispatch(context.WithoutCancel(ctx), pinStore, t, bl, bl.Registry, errors.New("build validation refused"))
			}
		}()
	}
	res, err := base.render(b.Steps)
	if err != nil {
		e2bErr(w, http.StatusBadRequest, err.Error())
		return
	}
	var bs *buildStore
	if len(res.Hashes) > 0 {
		bs, err = buildStorage(cfg)
		if err != nil {
			e2bErr(w, http.StatusServiceUnavailable, buildStorageMissing.Message)
			return
		}
	}
	fetch := map[string]string{}
	for _, hsh := range res.Hashes {
		key := contextKey(t.ProjectID, t.ID, hsh)
		if !bs.exists(ctx, key) {
			e2bErr(w, http.StatusBadRequest, fmt.Sprintf("files %s were not uploaded (GET /templates/%s/files/%s first)", hsh, t.ID, hsh))
			return
		}
		if fetch[hsh], err = bs.fetchURL(ctx, key); err != nil {
			e2bFail(w, err)
			return
		}
	}
	if err := h.sandboxUsageGate(ctx, c.proj, c.es); err != nil {
		e2bFail(w, err)
		return
	}
	bl.From, bl.StartCmd, bl.ReadyCmd = base.Ref, b.StartCmd, b.ReadyCmd
	bl.User, bl.Workdir = res.User, res.Workdir
	inheritFromParent(bl, base.Parent, b.StartCmd, b.ReadyCmd)
	// Observe cluster workers before the SQL admission transaction. The committed
	// reservation below covers the gap before Kubernetes exposes a new worker.
	active, err := c.ss.ActiveBuildWorkers(ctx, c.proj.ID)
	if err != nil {
		e2bFail(w, err)
		return
	}
	err = h.reserveBuildLaunch(ctx, c, t, bl, active)
	if err != nil {
		e2bFail(w, err)
		return
	}
	var buildProof *registrypins.BuildProof
	if pinStore != nil {
		buildProof, err = h.authorizeBuildDispatch(ctx, pinStore, t, bl)
		if err != nil {
			e2bFail(w, err)
			return
		}
	}
	launchCtx, cancelLaunch := context.WithTimeout(ctx, buildLaunchTimeout)
	req := sandbox.BuildRequest{
		ProjectID: t.ProjectID, TemplateID: t.ID, BuildID: bl.BuildID, Image: templateImage(cfg, t, bl.BuildID), Result: res,
		CPU: bl.BuildResources.CPU, MemoryGiB: bl.BuildResources.MemoryGiB, DiskGiB: bl.BuildResources.DiskGiB,
		Base: base.Ref, BaseAuth: base.Auth, BaseDockerConfig: base.DockerConfig, Pins: buildProof,
		FetchURL: func(hash string) string { return fetch[hash] },
	}
	if cfg.Import.Managed {
		req.RecordUID = func(uid string) error {
			// Keep the create UID even if the next cluster read or input write
			// fails and the rotation transaction rolls back.
			err := h.buildRegistryWrite(launchCtx, t, bl.BuildID, bl.Registry.Operation, buildDispatching, func(_ *sandboxTemplateDoc, cb *templateBuild) error {
				if cb.CancelRequested || cb.Registry.PodUID != "" && cb.Registry.PodUID != uid {
					return errBuildPinState
				}
				cb.Registry.PodUID = uid
				return nil
			})
			if err == nil {
				bl.Registry.PodUID = uid
			}
			return err
		}
		err = h.launchManagedBuild(launchCtx, c, req, base, b.FromImage, b.FromTemplate)
	} else {
		err = h.withSandboxStart(launchCtx, c.es.ID, func(startCtx context.Context) error { return c.ss.StartBuild(startCtx, req) })
	}
	if err == nil {
		err = launchCtx.Err()
	}
	cancelLaunch()
	if pinStore != nil && err != nil {
		dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), buildCompensationTimeout)
		defer cancel()
		if cfg.Import.Managed {
			_ = h.RevokeRegistryTokens(dctx, t.ProjectID, bl.BuildID)
		}
		if cfg.Import.Managed && errors.Is(err, sandbox.ErrBadBuild) {
			err = e2bStatusErr{http.StatusBadRequest, err.Error()}
		}
		if cfg.Import.Managed && errors.Is(err, registrypins.ErrBuildRejected) {
			err = e2bStatusErr{http.StatusServiceUnavailable, "The cluster could not admit the build. Try again later."}
		}
		if e := pinStore.CancelUnusedDispatch(dctx, buildProof, bl.Registry.Operation); e == nil {
			h.failBuildBeforeDispatch(dctx, pinStore, t, bl, bl.Registry, err)
		} else if !cfg.Import.Managed {
			h.markBuildPinUnknown(dctx, pinStore, t, bl, bl.Registry, false)
		}
	}

	if err != nil {
		h.recordBuildCancellation(ctx, t, bl)
		e2bFail(w, err)
		return
	}
	bl.Status = sandbox.BuildBuilding
	if pinStore != nil {
		st, e := c.ss.BuildPodState(ctx, t.ProjectID, bl.BuildID)
		if e == nil {
			e = h.observeBuildPins(ctx, pinStore, t, bl, st)
		}
		if e != nil {
			if cfg.Import.Managed {
				h.recordBuildCancellation(ctx, t, bl)
			} else {
				h.markBuildPinUnknown(context.WithoutCancel(ctx), pinStore, t, bl, bl.Registry, false)
			}
			e2bFail(w, e)
			return
		}
	} else if err := h.saveTemplate(ctx, t); err != nil {
		e2bFail(w, err)
		return
	}
	// The build is billed like a sandbox of its size while it runs (sandbox.buildData); the sync keeps the row.
	now := time.Now().UTC()
	data, _ := c.ss.BuildData(ctx, bl.BuildID)
	if data == nil {
		data = map[string]any{"kind": "build", "status": sandbox.StatusPending}
	}
	if _, err := h.cloud.Insert(ctx, &cloud.CloudResource{
		ServiceID: c.es.ID, Region: c.es.SandboxRegion(), ProjectID: c.proj.ID, Type: cloud.TypeSandbox,
		ExternalID: sandbox.BuildResourceID(bl.BuildID), Data: data, CreatedAt: &now, UpdatedAt: &now,
	}); err != nil {
		slog.Error("e2b: build cache row", "build", bl.BuildID, "err", err)
	}
	if err := ctx.Err(); err != nil {
		h.recordBuildCancellation(ctx, t, bl)
		e2bFail(w, err)
		return
	}
	h.templateAudit(c, "CLOUD_RESOURCE_ACTION", "BUILD_TEMPLATE", t)
	w.WriteHeader(http.StatusAccepted)
}

// templateImage is where a build pushes: the project's own repository under the template registry.
func templateImage(cfg sandbox.Config, t *sandboxTemplateDoc, buildID string) string {
	return fmt.Sprintf("%s/%s/%s:%s", strings.TrimRight(cfg.TemplateRegistry, "/"), t.ProjectID, t.ID, buildID)
}

// ---- GET /templates/{templateID}/builds/{buildID}/status ---------------------------------------

func (h *Handler) e2bTemplateBuildStatus(w http.ResponseWriter, r *http.Request) {
	c := e2bFrom(r)
	if !h.templatesOn(w) {
		return
	}
	ctx := r.Context()
	t, err := h.loadTemplate(ctx, c.templates(), chi.URLParam(r, "templateID"))
	if err != nil || t == nil {
		e2bErr(w, http.StatusNotFound, "template not found")
		return
	}
	bl := t.build(chi.URLParam(r, "buildID"))
	if bl == nil {
		e2bErr(w, http.StatusNotFound, "build not found")
		return
	}
	if t.Kind == "snapshot" && bl.Status == sandbox.BuildBuilding { // its result starts the storage billing
		if done, _ := h.finishSnapshot(ctx, c, t, bl, false); done {
			if ft, _ := h.loadTemplate(ctx, c.templates(), t.ID); ft != nil {
				adoptBuild(t, bl, ft)
			}
		}
	} else if bl.Registry != nil || buildNeedsSync(bl) {
		h.syncBuildPod(ctx, c, t, bl, true)
	}
	offset, _ := strconv.Atoi(r.URL.Query().Get("logsOffset"))
	page := buildLogPage(bl, offset)
	entries := make([]any, 0, len(page))
	for _, l := range page {
		entries = append(entries, logEntry(l))
	}
	out := map[string]any{"templateID": t.ID, "buildID": bl.BuildID, "status": buildPinSDKStatus(bl), "logs": page, "logEntries": entries, "nextLogsOffset": len(bl.Logs), "diagnostics": consoleDiagnosticsView(bl.Diagnostics)}
	if bl.Status == sandbox.BuildError {
		out["reason"] = map[string]any{"message": bl.Reason, "step": bl.Step, "logEntries": entries}
	}
	e2bJSON(w, http.StatusOK, out)
}

// logEntry parses kaniko's "LEVEL[time] message" lines loosely; anything else is info.
func logEntry(line string) map[string]any {
	level := "info"
	low := strings.ToLower(line)
	switch {
	case strings.Contains(low, "error"):
		level = "error"
	case strings.Contains(low, "warn"):
		level = "warn"
	}
	entry := map[string]any{"timestamp": time.Now().UTC().Format(time.RFC3339), "level": level, "message": line}
	if strings.HasPrefix(line, "[") {
		if phase, rest, ok := strings.Cut(line[1:], "] "); ok {
			entry["phase"] = phase
			if stamp, _, ok := strings.Cut(rest, " "); ok {
				if _, err := time.Parse(time.RFC3339Nano, stamp); err == nil {
					entry["timestamp"] = stamp
				}
			}
		}
	}
	return entry
}

// syncBuildPod reads the build pod and records a finished build. markGone: a missing pod means the build failed (the
// status endpoint); the background job leaves that to the next poll.
func (h *Handler) syncBuildPod(ctx context.Context, c *e2bCaller, t *sandboxTemplateDoc, bl *templateBuild, markGone bool) []string {
	if bl.Import != nil {
		return h.syncImport(ctx, c, t, bl)
	}
	if bl.Registry != nil {
		h.captureBuildArchive(ctx, c, t, bl)
		h.recoverPinnedBuild(ctx, c, t, bl)
		if ft, _ := h.loadTemplate(ctx, c.templates(), t.ID); ft != nil {
			adoptBuild(t, bl, ft)
		}
		h.cleanupBuildArchive(ctx, c, t, bl, time.Now().UTC())
		h.warmTemplate(ctx, c, t, bl)
		return bl.Logs
	}
	if bl.CancelRequested {
		return bl.Logs
	} // no ambiguous apply can be "canceled" by absence
	h.captureBuildArchive(ctx, c, t, bl)
	defer func() { h.cleanupBuildArchive(ctx, c, t, bl, time.Now().UTC()) }()
	st, err := c.ss.BuildPodState(ctx, t.ProjectID, bl.BuildID)
	if err != nil {
		return bl.Logs
	}
	if st == nil {
		if markGone {
			ft, _, _ := h.finishBuild(ctx, t.ProjectID, t.ID, bl.BuildID, func(_ *sandboxTemplateDoc, b *templateBuild) {
				b.Status, b.Reason = sandbox.BuildError, "the build disappeared before its outcome could be confirmed"
			}, nil)
			adoptBuild(t, bl, ft)
		}
		return bl.Logs
	}
	if data, err := c.ss.BuildData(ctx, bl.BuildID); err == nil && data != nil {
		if cr := h.e2bRow(ctx, c, sandbox.BuildResourceID(bl.BuildID)); cr != nil {
			cr.Data = data
			if _, err := h.cloud.Update(ctx, cr); err != nil {
				slog.Warn("e2b: build cache update", "build", bl.BuildID, "err", err)
			}
		}
	}
	if !buildTerminal(bl) && st.Pod.Terminal() {
		capture := terminalBuildCapture(ctx, c, t, bl, st)
		reg := strings.TrimRight(c.ss.Config().TemplateRegistry, "/")
		ft, _, err := h.finishBuild(ctx, t.ProjectID, t.ID, bl.BuildID, func(ft *sandboxTemplateDoc, b *templateBuild) {
			capture(b)
			b.Status, b.Reason, b.Step = st.Status, st.Reason, st.Step
			if st.Status == sandbox.BuildReady {
				b.Image = fmt.Sprintf("%s/%s/%s@%s", reg, ft.ProjectID, ft.ID, st.Digest)
				for _, tg := range b.Tags {
					ft.Tags[tg] = b.BuildID
				}
			}
		}, nil)
		if err != nil {
			slog.Error("e2b: save build result", "build", bl.BuildID, "err", err)
		}
		adoptBuild(t, bl, ft)
	}
	return bl.Logs
}

// adoptBuild copies the recorded state of bl (and the tags) from the template as saved into the caller's copy, so a
// handler answering from it reports the result it just recorded.
func adoptBuild(t *sandboxTemplateDoc, bl *templateBuild, saved *sandboxTemplateDoc) {
	if saved == nil {
		return
	}
	if b := saved.build(bl.BuildID); b != nil {
		*bl = *b
	}
	t.Tags = saved.Tags
}

// finishBuild records a build's result on the template as it is now, under a row lock: other requests may have added
// builds or moved tags since the caller read it, and two finishers (the status endpoint, the background job) may race.
// changed=false: the build was already finished or is gone. FinishedAt is set here. with (may be nil) writes what belongs to
// the result in the same transaction: when it fails the build stays as it was, for the next finisher.
func (h *Handler) finishBuild(ctx context.Context, projectID, templateID, buildID string, apply func(t *sandboxTemplateDoc, b *templateBuild), with func(ctx context.Context, t *sandboxTemplateDoc) error) (*sandboxTemplateDoc, bool, error) {
	var out *sandboxTemplateDoc
	changed := false
	err := h.sbTemplates.DB().WithTx(ctx, func(tc context.Context) error {
		var t sandboxTemplateDoc
		found, err := h.sbTemplates.GetForUpdate(tc, templateID, &t)
		if err != nil || !found || t.ProjectID != projectID {
			return err
		}
		out = &t
		b := t.build(buildID)
		if b == nil || b.Status == sandbox.BuildReady || b.Status == sandbox.BuildError {
			return nil
		}
		if t.Tags == nil {
			t.Tags = map[string]string{}
		}
		apply(&t, b)
		fin := time.Now().UTC()
		b.FinishedAt = &fin
		changed = true
		// This is the freshly locked row, not a stale generic save. Re-merging
		// would overwrite this finisher's legitimate BUILDING->READY transition.
		t.UpdatedAt = &fin
		trimBuilds(&t)
		if _, err = h.sbTemplates.Replace(tc, t.ID, &t); err != nil || with == nil {
			return err
		}
		return with(tc, &t)
	})
	return out, changed, err
}

// ---- templates: list / get / delete / tags -----------------------------------------------------

// projectTemplates are the templates and named snapshots among the records of (ofLocation), by name.
func (h *Handler) projectTemplates(ctx context.Context, of pgdoc.M) ([]sandboxTemplateDoc, error) {
	if h.sbTemplates == nil {
		return nil, nil
	}
	var all, ts []sandboxTemplateDoc
	if err := h.sbTemplates.Find(ctx, of, &all); err != nil {
		return nil, err
	}
	for _, t := range all {
		if !t.Internal {
			ts = append(ts, t)
		}
	}
	sort.Slice(ts, func(i, j int) bool { return ts[i].Name < ts[j].Name })
	return ts, nil
}

func (t *sandboxTemplateDoc) defaultBuild() *templateBuild {
	if id, ok := t.Tags["default"]; ok {
		if b := t.build(id); b != nil && buildPinSDKStatus(b) == sandbox.BuildReady {
			return b
		}
	}
	for i := len(t.Builds) - 1; i >= 0; i-- {
		if buildPinSDKStatus(&t.Builds[i]) == sandbox.BuildReady {
			return &t.Builds[i]
		}
	}
	return nil
}

func (t *sandboxTemplateDoc) e2bView() map[string]any {
	tags := make([]string, 0, len(t.Tags))
	for tg := range t.Tags {
		tags = append(tags, tg)
	}
	sort.Strings(tags)
	status, buildID := "waiting", ""
	if n := len(t.Builds); n > 0 {
		status, buildID = buildPinSDKStatus(&t.Builds[n-1]), t.Builds[n-1].BuildID
	}
	return map[string]any{
		"templateID": t.ID, "buildID": buildID, "cpuCount": t.CPU, "memoryMB": t.MemoryGiB * 1024, "diskSizeMB": 0,
		"public": false, "aliases": t.names(), "names": t.names(), "tags": tags,
		"envdVersion": sandbox.EnvdVersion, "buildStatus": status, "buildCount": len(t.Builds), "spawnCount": 0,
		"createdAt": e2bTime(t.CreatedAt), "updatedAt": e2bTime(t.UpdatedAt, t.CreatedAt), "createdBy": nil, "lastSpawnedAt": nil,
	}
}

// resolveCustomTemplate maps a create's template ("name", "name:tag", "<id>", "<id>:tag") to a project template's
// ready build. nil = not a project template (the caller tries built-ins). Only the records of (ofLocation) are read, so
// a template of another project, or of another location, is "not found".
func (h *Handler) resolveCustomTemplate(ctx context.Context, of pgdoc.M, ref string) (*sandbox.Template, string, error) {
	t, name, _, err := h.resolveCustomTemplateWithKind(ctx, of, ref)
	return t, name, err
}

// Resolve the kind from the same owned record as the ready image, never a second lookup or caller flag.
func (h *Handler) resolveCustomTemplateWithKind(ctx context.Context, of pgdoc.M, ref string) (*sandbox.Template, string, string, error) {
	t, name, kind, _, err := h.resolveCustomTemplateCandidate(ctx, of, ref)
	return t, name, kind, err
}

// Same read supplies both the early CREATE candidate and all inherited settings.
func (h *Handler) resolveCustomTemplateCandidate(ctx context.Context, of pgdoc.M, ref string) (*sandbox.Template, string, string, *sandbox.RuntimeCreateSource, error) {
	if h.sbTemplates == nil {
		return nil, "", "", nil, nil
	}
	name, tag := splitNameTag(ref)
	t, err := h.loadTemplate(ctx, of, name)
	if err != nil || t == nil {
		return nil, "", "", nil, err
	}
	var bl *templateBuild
	if tag == "" {
		bl = t.defaultBuild()
	} else if id, ok := t.Tags[tag]; ok {
		bl = t.build(id)
	}
	if t.Deleting || bl == nil || buildPinSDKStatus(bl) != sandbox.BuildReady || bl.Image == "" {
		return nil, "", "", nil, fmt.Errorf("%w: template %q has no ready build", sandbox.ErrBadTemplate, ref)
	}
	effective := &sandbox.Template{
		Image: bl.Image, CPU: t.CPU, MemoryGiB: t.MemoryGiB, GPU: t.GPU, StartCmd: bl.StartCmd, ReadyCmd: bl.ReadyCmd,
		User: bl.User, Workdir: bl.Workdir, StartAsRoot: bl.StartAsRoot, Description: "custom template " + t.Name,
	}
	return effective, t.Name, t.Kind, runtimeSource(t, bl, ref, effective), nil
}

// templateAudit logs what a member did to a template or a snapshot, over the E2B API or in the console.
func (h *Handler) templateAudit(c *e2bCaller, action, verb string, t *sandboxTemplateDoc) {
	if h.audit == nil {
		return
	}
	kind := "SANDBOX_TEMPLATE"
	if t.Kind == "snapshot" {
		kind = cloud.TypeSandboxSnapshot
	}
	h.cloudResourceAudit(c.user, c.proj, action, verb, &cloud.CloudResource{ID: t.ID, ExternalID: t.ID, Type: kind, Data: map[string]any{"name": t.Name}})
}

func (h *Handler) e2bTemplateDelete(w http.ResponseWriter, r *http.Request) {
	c := e2bFrom(r)
	if !h.templatesOn(w) {
		return
	}
	t, err := h.loadTemplate(r.Context(), c.templates(), chi.URLParam(r, "templateID"))
	if err != nil || t == nil || t.Internal { // a paused sandbox's snapshot goes with the sandbox (DELETE /sandboxes/{id})
		e2bErr(w, http.StatusNotFound, "template not found")
		return
	}
	if err := h.deleteTemplate(r.Context(), c.ss, t); err != nil {
		e2bFail(w, err)
		return
	}
	h.templateAudit(c, "CLOUD_RESOURCE_DELETE", "", t)
	w.WriteHeader(http.StatusNoContent)
}

// errContextRunning: an upload that began before the deletion can still store a file, until it ends or its time is up.
var errContextRunning = e2bStatusErr{http.StatusServiceUnavailable, "an upload of a build context for this template has not ended; delete the template again later"}

// errContextsLeft: the build storage still holds files of a template that is being deleted.
var errContextsLeft = e2bStatusErr{http.StatusServiceUnavailable, "the build storage did not delete all files of the template; delete it again"}

// deleteTemplate removes a template's build pods, its contexts and its record, and ends a snapshot's storage billing.
// Its images go with the next registry prune (nothing references them any more).
func (h *Handler) deleteTemplate(ctx context.Context, ss *sandbox.Service, t *sandboxTemplateDoc) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := h.freezeTemplateDeletion(ctx, t); err != nil {
		return err
	}
	if err := h.rememberRetiredImports(ctx, ss.Config(), t); err != nil {
		return err
	}
	if err := h.retireImportPins(ctx, ss, t); err != nil {
		return err
	}
	cleanupBuilds := append([]templateBuild(nil), t.Builds...)
	if err := h.retireTemplatePins(ctx, ss, t); err != nil {
		return err
	}
	if t.Kind == "snapshot" {
		cr, err := h.cloud.FindByServiceIDAndExternalID(ctx, ss.ServiceID(), t.ID)
		if err != nil {
			return err
		}
		if cr != nil && cr.ProjectID == t.ProjectID && cr.Type == cloud.TypeSandboxSnapshot {
			if err := h.cloud.DeleteAndArchive(ctx, cr, time.Now().UTC()); err != nil {
				return err
			}
		}
	}
	for _, b := range cleanupBuilds {
		if b.Import != nil {
			_ = ss.DeleteImport(ctx, b.BuildID)
			continue
		}
		if t.ManagedBuild {
			if b.Registry != nil && b.Registry.PodUID != "" {
				if err := ss.CleanupManagedBuild(ctx, t.ProjectID, b.BuildID, b.Registry.PodUID); err != nil {
					return err
				}
			}
		} else {
			_ = ss.DeleteBuild(ctx, b.BuildID)
		}
	}
	if bs, err := buildStorage(ss.Config()); !ss.Config().Import.Managed && err == nil {
		// Asked before the listing: an upload that ends in between is in it.
		running, err := h.sbTemplates.DB().C(contextUploads).Exists(ctx, pgdoc.M{"projectId": t.ProjectID, "templateId": t.ID, "until": pgdoc.M{"$gt": time.Now().UTC()}})
		if err != nil {
			return err
		}
		if err := bs.deletePrefix(ctx, t.ProjectID+"/"+t.ID+"/"); err != nil { // the frozen record stays, for the next try
			slog.Warn("e2b: delete template", "template", t.ID, "err", err)
			return errContextsLeft
		}
		if running {
			return errContextRunning
		}
	}
	_, err := h.sbTemplates.DeleteOne(ctx, pgdoc.M{"_id": t.ID, "projectId": t.ProjectID})
	return err
}

func (h *Handler) e2bTemplateTags(w http.ResponseWriter, r *http.Request) {
	c := e2bFrom(r)
	if !h.templatesOn(w) {
		return
	}
	t, err := h.loadTemplate(r.Context(), c.templates(), chi.URLParam(r, "templateID"))
	if err != nil || t == nil {
		e2bErr(w, http.StatusNotFound, "template not found")
		return
	}
	out := []any{}
	for tg, id := range t.Tags {
		created := e2bTime()
		if b := t.build(id); b != nil {
			created = e2bTime(b.FinishedAt, b.CreatedAt)
		}
		out = append(out, map[string]any{"tag": tg, "buildID": id, "createdAt": created})
	}
	e2bJSON(w, http.StatusOK, out)
}

// POST /templates/tags {target: "name:tag", tags: [...]} — point more tags at target's build.
func (h *Handler) e2bTemplateTagsAssign(w http.ResponseWriter, r *http.Request) {
	c := e2bFrom(r)
	if !h.templatesOn(w) {
		return
	}
	var b struct {
		Target string   `json:"target"`
		Tags   []string `json:"tags"`
	}
	if !decodeE2B(w, r, &b) {
		return
	}
	name, tag := splitNameTag(b.Target)
	t, err := h.loadTemplate(r.Context(), c.templates(), name)
	if err != nil || t == nil {
		e2bErr(w, http.StatusNotFound, "template not found")
		return
	}
	var bl *templateBuild
	if tag == "" {
		bl = t.defaultBuild()
	} else if id, ok := t.Tags[tag]; ok {
		bl = t.build(id)
	}
	if bl == nil {
		e2bErr(w, http.StatusNotFound, "target build not found")
		return
	}
	for _, tg := range b.Tags {
		if !templateTagRe.MatchString(tg) {
			e2bErr(w, http.StatusBadRequest, fmt.Sprintf("invalid tag %q", tg))
			return
		}
		t.Tags[tg] = bl.BuildID
	}
	if err := h.saveTemplate(r.Context(), t); err != nil {
		e2bFail(w, err)
		return
	}
	h.templateAudit(c, "CLOUD_RESOURCE_ACTION", "SET_TEMPLATE_TAGS", t)
	e2bJSON(w, http.StatusCreated, map[string]any{"buildID": bl.BuildID, "tags": b.Tags})
}

// DELETE /templates/tags {name, tags}
func (h *Handler) e2bTemplateTagsRemove(w http.ResponseWriter, r *http.Request) {
	c := e2bFrom(r)
	if !h.templatesOn(w) {
		return
	}
	var b struct {
		Name string   `json:"name"`
		Tags []string `json:"tags"`
	}
	if !decodeE2B(w, r, &b) {
		return
	}
	name, _ := splitNameTag(b.Name)
	t, err := h.loadTemplate(r.Context(), c.templates(), name)
	if err != nil || t == nil {
		e2bErr(w, http.StatusNotFound, "template not found")
		return
	}
	for _, tg := range b.Tags {
		delete(t.Tags, tg)
	}
	if err := h.saveTemplate(r.Context(), t); err != nil {
		e2bFail(w, err)
		return
	}
	h.templateAudit(c, "CLOUD_RESOURCE_ACTION", "SET_TEMPLATE_TAGS", t)
	w.WriteHeader(http.StatusNoContent)
}
