package project

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/registrypins"
	"github.com/mutex-solutions/proxcloud/internal/sandboximport"
)

const maxTemplateAliases = 19

type templateImport struct {
	Source      string                   `json:"source"`
	Destination string                   `json:"destination"`
	Key         string                   `json:"key"`
	Result      *sandboximport.Result    `json:"result,omitempty"`
	Registry    *importRegistryOperation `json:"registryOperation,omitempty"`
}

type importTemplateRequest struct {
	Source   string   `json:"source"`
	Name     string   `json:"name"`
	Aliases  []string `json:"aliases,omitempty"`
	Tags     []string `json:"tags,omitempty"`
	CPUCount int      `json:"cpuCount,omitempty"`
	MemoryMB int      `json:"memoryMB,omitempty"`
	User     string   `json:"user,omitempty"`
	Workdir  string   `json:"workdir,omitempty"`
	StartCmd string   `json:"startCmd,omitempty"`
	ReadyCmd string   `json:"readyCmd,omitempty"`
	Registry *struct {
		Username string `json:"username"`
		Password string `json:"password"`
	} `json:"registry,omitempty"`
}

func (t *sandboxTemplateDoc) names() []string   { return append([]string{t.Name}, t.Aliases...) }
func projectTemplateLock(project string) string { return "sandbox-template-names:" + project }

// Successful builds are durable artifact roots, not disposable logs. Until an explicit
// reference-aware history deletion API exists, keep ALL successes, tagged builds and active
// work; bound only unreferenced failed history. This deliberately prefers storage over data loss.
func retainTemplateBuilds(t *sandboxTemplateDoc) {
	trimBuilds(t)
}

func importKey(b importTemplateRequest, cpu, mem int) string {
	// Aliases/tags and credentials are NOT part of settings or persisted provenance.
	raw, _ := json.Marshal([]any{b.Source, cpu, mem, b.User, b.Workdir, b.StartCmd, b.ReadyCmd})
	s := sha256.Sum256(raw)
	return hex.EncodeToString(s[:])
}
func validateImportRequest(b *importTemplateRequest, project string, cfg sandbox.Config) error {
	policy := cfg.ImportPolicy()
	canonical, err := policy.Source(b.Source, project)
	if err != nil {
		return err
	}
	if (cfg.Import.Managed || canonical) && b.Registry != nil {
		return errors.New("managed project images use runtime pull verification; do not supply registry credentials")
	}
	if !cfg.Import.Managed && !canonical && b.Registry == nil && !cfg.Import.AllowAnonymous {
		return errors.New("approved external sources require explicit registry credentials")
	}
	if b.Registry != nil && (b.Registry.Username == "" || b.Registry.Password == "") {
		return errors.New("registry.username and registry.password must both be supplied; anonymous access requires the operator allowAnonymous policy")
	}
	if b.Registry != nil && (len(b.Registry.Username) > 1024 || len(b.Registry.Password) > 32<<10 || strings.ContainsAny(b.Registry.Username, ":\x00\r\n")) {
		return errors.New("invalid registry credentials")
	}
	if len(b.Aliases) > maxTemplateAliases || len(b.Tags) > 64 {
		return errors.New("at most 19 aliases and 64 tags")
	}
	for _, n := range append(append([]string{b.Name}, b.Aliases...), b.Tags...) {
		if !templateTagRe.MatchString(n) {
			return errors.New("name, aliases and tags must be 1-63 lowercase letters, digits, '.', '_' or '-'")
		}
	}
	for _, n := range append([]string{b.Name}, b.Aliases...) {
		if _, ok := cfg.Templates[n]; ok {
			return errors.New("name or alias collides with a built-in template")
		}
	}
	if b.CPUCount < 0 || b.MemoryMB < 0 {
		return errors.New("runtime size must be positive when specified")
	}
	cpu, mem := templateSize(b.CPUCount, b.MemoryMB)
	lim := cfg.WithDefaults().Limits
	if cpu > lim.MaxCPU || mem > lim.MaxMemoryGiB {
		return errors.New("runtime size exceeds the location limits")
	}
	if err = sandboximport.ValidateRuntime(b.User, b.Workdir); err != nil {
		return err
	}
	if len(b.StartCmd) > 32<<10 || len(b.ReadyCmd) > 32<<10 || strings.ContainsRune(b.StartCmd, '\x00') || strings.ContainsRune(b.ReadyCmd, '\x00') {
		return errors.New("startCmd and readyCmd must be at most 32768 bytes and contain no NUL")
	}
	return nil
}

// The policy has already passed importReason. A bad build here means a missing or invalid worker image.
func importWorkerReason(err error) *templateReason {
	var apiErr *kamajik8s.APIError
	if errors.As(err, &apiErr) && apiErr.Status == http.StatusUnauthorized {
		return &templateReason{"worker_credential", "The cluster rejected the platform's login. Ask your operator to check the provider credential."}
	}
	if kamajik8s.Forbidden(err) {
		return &templateReason{"worker_permission", "The platform cannot read the import worker setting. Ask your operator to check permissions."}
	}
	if errors.Is(err, sandbox.ErrBadBuild) {
		return &templateReason{"worker_config", "The import worker image is missing or invalid. Ask your operator to check it."}
	}
	return &templateReason{"worker_unavailable", "The import worker is not ready yet. Try again in a minute."}
}

func (h *Handler) importReason(ctx context.Context, c *e2bCaller) *templateReason {
	if reason := c.templatesOff(); reason != nil {
		return reason
	}
	if c.ss.Config().Import.Managed {
		if _, reason := h.managedImportAdmission(ctx, c); reason != nil {
			return reason
		}
	}
	if c.ss.ValidateImportPolicy() != nil {
		return &templateReason{"import_policy", "The import settings are invalid at this location. Ask your operator to check them."}
	}
	if h.sbBuildPinsDB == nil {
		return &templateReason{"import_pins", "This location cannot protect imported images from deletion. Contact your operator."}
	}
	return nil
}

// POST /templates/import: ProxCloud extension under the SAME project API-key middleware.
func (h *Handler) e2bTemplateImport(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
	defer cancel()
	r = r.WithContext(ctx)
	c := e2bFrom(r)
	if !h.templatesOn(w) {
		return
	}
	var b importTemplateRequest
	if !decodeE2B(w, r, &b) {
		return
	}
	// Check the location before validating the source: a missing registry is not a bad digest.
	if reason := h.importReason(ctx, c); reason != nil {
		code := http.StatusServiceUnavailable
		if reason.Code == "registry_read" {
			code = http.StatusForbidden
		}
		e2bErr(w, code, reason.Message)
		return
	}
	cfg := c.ss.Config()
	if err := validateImportRequest(&b, c.proj.ID, cfg); err != nil {
		e2bErr(w, 400, err.Error())
		return
	}
	if err := h.sandboxUsageGate(r.Context(), c.proj, c.es); err != nil {
		e2bFail(w, err)
		return
	}
	if _, err := c.ss.ImportWorker(r.Context()); err != nil {
		e2bErr(w, http.StatusServiceUnavailable, importWorkerReason(err).Message)
		return
	}
	inPlace, _ := cfg.ImportPolicy().Source(b.Source, c.proj.ID)
	var paired *externalservice.ExternalService
	active, err := c.ss.ActiveBuildWorkers(r.Context(), c.proj.ID)
	if err != nil {
		e2bFail(w, err)
		return
	}
	if err := h.sbTemplates.Ensure(r.Context()); err != nil {
		e2bFail(w, err)
		return
	}
	var t *sandboxTemplateDoc
	var bl *templateBuild
	created := false
	err = h.sbTemplates.DB().WithTx(r.Context(), func(ctx context.Context) error {
		if err := h.sbTemplates.DB().LockXact(ctx, projectTemplateLock(c.proj.ID)); err != nil {
			return err
		}
		if err := h.sbTemplates.DB().LockXact(ctx, "sandbox-registry-references"); err != nil {
			return err
		}
		if cfg.Import.Managed {
			if err := h.sbTemplates.DB().LockXact(ctx, "platform-run:"+c.es.OwningInstallation()); err != nil {
				return err
			}
			var reason *templateReason
			paired, reason = h.managedImportAdmission(ctx, c)
			if reason != nil {
				return errManagedImportClosed
			}
		}
		var all []sandboxTemplateDoc
		if err := h.sbTemplates.Find(ctx, c.templates(), &all); err != nil {
			return err
		}
		cpu, mem := templateSize(b.CPUCount, b.MemoryMB)
		key := importKey(b, cpu, mem)
		// Dedup strictly within the authorized project and exact source/settings. Never consult another tenant.
		for i := range all {
			v := &all[i]
			if v.Internal || v.Deleting {
				continue
			}
			for j := range v.Builds {
				bb := &v.Builds[j]
				if bb.Import != nil && bb.Import.Key == key && v.CPU == cpu && v.MemoryGiB == mem {
					t = v
					bl = bb
					break
				}
			}
			if t != nil {
				break
			}
		}
		if t != nil {
			var locked sandboxTemplateDoc
			found, err := h.sbTemplates.GetForUpdate(ctx, t.ID, &locked)
			if err != nil {
				return err
			}
			if !found || locked.Deleting {
				return sandbox.ErrNotFound
			}
			id := bl.BuildID
			t = &locked
			bl = t.build(id)
			if bl == nil {
				return sandbox.ErrNotFound
			}
		}
		names := append([]string{b.Name}, b.Aliases...)
		for _, v := range all {
			for _, n := range names {
				if (slices.Contains(v.names(), n) || v.ID == n) && (t == nil || v.ID != t.ID) {
					return errImportConflict
				}
			}
		}
		now := time.Now().UTC()
		if t == nil {
			count := 0
			for _, v := range all {
				if !v.Internal {
					count++
				}
			}
			if count >= maxTemplatesPerProject {
				return sandbox.ErrQuotaExceeded
			}
			if err := h.workerAdmission(ctx, c, "", active); err != nil {
				return err
			}
			id := newTemplateID()
			buildID := uuid.NewString()
			dest := strings.TrimRight(c.ss.Config().TemplateRegistry, "/") + "/" + c.proj.ID + "/" + id + ":" + buildID
			if inPlace {
				dest = strings.Split(b.Source, "@")[0]
			}
			t = &sandboxTemplateDoc{ID: id, ProjectID: c.proj.ID, ServiceID: c.es.ID, Name: b.Name, CPU: cpu, MemoryGiB: mem, Tags: map[string]string{}, CreatedAt: &now, UpdatedAt: &now}
			bb := templateBuild{BuildID: buildID, Status: sandbox.BuildWaiting, From: b.Source, User: b.User, Workdir: b.Workdir, StartCmd: b.StartCmd, ReadyCmd: b.ReadyCmd, CreatedAt: &now, Import: &templateImport{Source: b.Source, Destination: dest, Key: key, Registry: &importRegistryOperation{Operation: registrypins.Operation{ID: uuid.NewString(), ProjectID: c.proj.ID, Owner: "import:" + id + ":" + buildID, Generation: uuid.NewString()}, State: buildPreparing}}}
			if paired != nil {
				bb.Import.Registry.RegistryID = paired.ID
				t.ManagedImport = true
			}
			t.Builds = []templateBuild{bb}
			bl = &t.Builds[0]
			created = true
		}
		for _, n := range names {
			if n != t.Name && !slices.Contains(t.Aliases, n) {
				t.Aliases = append(t.Aliases, n)
			}
		}
		if len(t.Aliases) > 19 {
			return errImportConflict
		}
		tags := b.Tags
		if len(tags) == 0 {
			tags = []string{"default"}
		}
		for _, tg := range tags {
			if !slices.Contains(bl.Tags, tg) {
				bl.Tags = append(bl.Tags, tg)
			}
			if buildPinSDKStatus(bl) == sandbox.BuildReady {
				t.Tags[tg] = bl.BuildID
			}
		}
		t.UpdatedAt = &now
		if created {
			return h.sbTemplates.Upsert(ctx, t.ID, t)
		}
		_, err := h.sbTemplates.Replace(ctx, t.ID, t)
		return err
	})
	if err != nil {
		switch {
		case errors.Is(err, errManagedImportClosed):
			e2bErr(w, 503, errManagedImportClosed.Error())
		case errors.Is(err, errImportConflict):
			e2bErr(w, 409, "name or alias already identifies a different template/settings")
		case errors.Is(err, sandbox.ErrQuotaExceeded):
			e2bErr(w, 429, "template or concurrent import/build quota exceeded")
		default:
			e2bFail(w, err)
		}
		return
	}
	if created {
		var dc []byte
		if !inPlace && paired == nil {
			dc = []byte(`{"auths":{}}`)
		}
		if b.Registry != nil {
			host, _, _ := strings.Cut(b.Source, "/")
			dc, _ = json.Marshal(map[string]any{"auths": map[string]any{host: map[string]string{"auth": base64.StdEncoding.EncodeToString([]byte(b.Registry.Username + ":" + b.Registry.Password))}}})
		}
		if paired != nil && !inPlace {
			if err := h.holdImportSource(ctx, c, paired, t, bl); err != nil {
				_ = h.importOperationWrite(context.WithoutCancel(ctx), t, bl, buildPreparing, func(_ *sandboxTemplateDoc, cb *templateBuild) error {
					cb.Import.Registry.State, cb.Status, cb.Reason = buildPinFailed, sandbox.BuildError, "ordinary source could not be held; no worker was dispatched"
					return nil
				})
				e2bErr(w, 503, "The source digest could not be held in the project registry")
				return
			}
		}
		store, proof, err := h.acquireImportDispatch(r.Context(), c, t, bl)
		if err != nil {
			e2bFail(w, err)
			return
		}
		req := sandbox.ImportRequest{ProjectID: t.ProjectID, TemplateID: t.ID, BuildID: bl.BuildID, Source: b.Source, Destination: bl.Import.Destination, DockerConfig: dc, Pins: proof}
		launch, cancel := context.WithTimeout(r.Context(), buildLaunchTimeout)
		if paired != nil {
			err = h.issueImportAuth(launch, paired, &req, inPlace)
		}
		if err == nil {
			err = h.withSandboxStart(launch, c.es.ID, func(ctx context.Context) error {
				if paired == nil {
					return c.ss.StartImport(ctx, req)
				}
				return h.sbTemplates.DB().WithTx(ctx, func(ctx context.Context) error {
					if err := h.sbTemplates.DB().LockXact(ctx, "platform-run:"+c.es.OwningInstallation()); err != nil {
						return err
					}
					cur, err := h.esSvc.Get(ctx, c.es.ID)
					if err != nil {
						return err
					}
					if cur.IsDisabled() || cur.OwningInstallation() != c.es.OwningInstallation() || cur.SandboxConfig().Import.WorkerImage != cfg.Import.WorkerImage || cur.SandboxConfig().Import.RegistryID != cfg.Import.RegistryID {
						return errManagedImportClosed
					}
					current, err := h.svc.GetProjectByID(ctx, t.ProjectID)
					if err != nil {
						return err
					}
					if err := refuseNewUsage(current); err != nil {
						return err
					}
					fresh := *c
					fresh.es, fresh.proj = cur, current
					if _, reason := h.managedImportAdmission(ctx, &fresh); reason != nil {
						return errManagedImportClosed
					}
					return c.ss.StartImport(ctx, req)
				})
			})
		}
		if err == nil {
			err = launch.Err()
		}
		cancel()
		if err != nil {
			h.compensateImportLaunch(r.Context(), store, proof, t, bl)
			if errors.Is(err, errManagedImportClosed) {
				e2bErr(w, 503, errManagedImportClosed.Error())
			} else {
				e2bErr(w, 503, "trusted import worker outcome could not be confirmed")
			}
			return
		}
	}
	action := "CLOUD_RESOURCE_ACTION" // the names and tags of one that was imported before
	if created {
		action = "CLOUD_RESOURCE_CREATE"
	}
	h.templateAudit(c, action, "IMPORT_TEMPLATE", t)
	e2bJSON(w, http.StatusAccepted, map[string]any{"templateID": t.ID, "buildID": bl.BuildID, "status": buildPinSDKStatus(bl), "aliases": t.names(), "reused": !created})
}

// workerAdmission must run under projectTemplateLock. Union durable in-flight
// reservations with live workers so a reserve-before-pod snapshot/import is visible
// and a surviving pod after an uncertain write still consumes its slot. Ordinary
// waiting v3 contexts are not started workers and must not exhaust this quota.
func (h *Handler) workerAdmission(ctx context.Context, c *e2bCaller, excludeBuildID string, observed map[string]bool) error {
	if err := h.admitInTx(ctx, h.sbTemplates.DB(), c.proj); err != nil {
		return err
	}
	active := make(map[string]bool, len(observed))
	for id, live := range observed {
		active[id] = live
	}
	where, limit := c.templates(), c.ss.Config().WithDefaults().Build.MaxConcurrent
	managed := c.ss.Config().Import.Managed
	if managed {
		// One registered sandbox service per installation. Both reservation
		// paths hold platform-run across this read and their durable claim.
		where, limit = pgdoc.M{"serviceId": c.es.ID}, 1
	}
	var all []sandboxTemplateDoc
	if err := h.sbTemplates.Find(ctx, where, &all); err != nil {
		return err
	}
	for _, t := range all {
		for _, b := range t.Builds {
			if b.WorkerGone || managed && !holdsWorkerSlot(&b) {
				continue
			}
			if buildPinActive(b) || b.CancelRequested && !buildTerminal(&b) || b.Status == sandbox.BuildBuilding || b.Status == sandbox.BuildWaiting && b.Import != nil {
				active[b.BuildID] = true
			}
		}
	}
	delete(active, excludeBuildID)
	if len(active) >= limit {
		return sandbox.ErrQuotaExceeded
	}
	return nil
}

// holdsWorkerSlot is false once the attempt cannot have a worker. Its image pins
// can outlive the slot, and a live late pod still counts on its own.
func holdsWorkerSlot(b *templateBuild) bool {
	if b.WorkerGone {
		return false
	}
	switch {
	case b.Import != nil && b.Import.Registry != nil:
		// An import takes the slot with its record. UNKNOWN before the launch was saved can never dispatch.
		state := b.Import.Registry.State
		return state != buildTerminalObserved && (state != buildPinUnknown || b.LaunchStartedAt != nil)
	case b.Registry != nil:
		// A RUN candidate takes it with its launch reservation. Two simultaneous candidates must not reject each other.
		return b.Registry.State != buildTerminalObserved && b.LaunchStartedAt != nil
	}
	return true
}

var errImportConflict = errors.New("import alias conflict")
var errManagedImportClosed = errors.New("Imports are off or not ready for this project. The operator must apply the import setting, and both services must be attached in this location.")

func (h *Handler) syncImport(ctx context.Context, c *e2bCaller, t *sandboxTemplateDoc, b *templateBuild) []string {
	h.settleImportWorker(ctx, c, t, b)
	op := b.Import.Registry
	releaseSource := func() {
		if b.Import.Registry.SourceHold == nil {
			return
		}
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), buildCompensationTimeout)
		defer cancel()
		if h.RevokeRegistryTokens(cleanup, t.ProjectID, b.BuildID) == nil {
			_ = h.releaseImportSource(cleanup, t, b)
		}
	}
	if op != nil && op.SourceHold != nil && (op.State == buildPinFailed || b.WorkerGone) {
		releaseSource()
		return b.Logs
	}
	if op == nil || op.State == buildPinUnknown {
		return b.Logs
	}
	if op.State == buildPreparing || op.State == buildPinned {
		if op.RegistryID != "" && b.CreatedAt != nil && time.Since(*b.CreatedAt) > sandbox.BuildTimeout+5*time.Minute {
			if store, err := h.buildPinStore(c.ss.Config()); err == nil && store != nil {
				h.markImportUnknown(ctx, store, t, b, false)
			}
		}
		return b.Logs
	}
	if op.State != buildPinFinished {
		status, result, reason, err := c.ss.ImportState(ctx, t.ProjectID, b.BuildID)
		if op.State == buildTerminalObserved {
			status, result, reason = b.Status, b.Import.Result, b.Reason
			err = nil
		}
		if err != nil || status != sandbox.BuildReady && status != sandbox.BuildError {
			// A timeout or absent worker is ambiguous, never known no-effect.
			if b.CreatedAt != nil && time.Since(*b.CreatedAt) > sandbox.BuildTimeout+5*time.Minute {
				if store, err := h.buildPinStore(c.ss.Config()); err == nil && store != nil {
					h.markImportUnknown(ctx, store, t, b, false)
				}
			}
			return b.Logs
		}
		if err := h.finishImportPins(ctx, c, t, b, status, result, reason); err != nil {
			if !buildUnsettled(*b) { // the worker ended without a usable result
				releaseSource()
			}
			return b.Logs
		}
	}
	if b.Import.Registry.State == buildPinFinished {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		if b.Import.Registry.SourceHold != nil {
			if err := h.RevokeRegistryTokens(cleanup, t.ProjectID, b.BuildID); err != nil {
				cancel()
				return b.Logs
			}
			if err := h.releaseImportSource(cleanup, t, b); err != nil {
				cancel()
				return b.Logs
			}
		}
		_ = c.ss.DeleteImport(cleanup, b.BuildID)
		cancel()
		if !t.ManagedImport || !c.proj.Deleting() {
			h.warmTemplate(ctx, c, t, b)
		}
	}
	return b.Logs
}

func (h *Handler) e2bTemplateAliases(w http.ResponseWriter, r *http.Request) {
	c := e2bFrom(r)
	if !h.templatesOn(w) {
		return
	}
	var b struct {
		Aliases []string `json:"aliases"`
	}
	if !decodeE2B(w, r, &b) {
		return
	}
	if len(b.Aliases) > maxTemplateAliases {
		e2bErr(w, 400, "send at most 19 aliases per request")
		return
	}
	for _, a := range b.Aliases {
		if !templateTagRe.MatchString(a) {
			e2bErr(w, 400, "invalid alias")
			return
		}
		if _, ok := c.ss.Config().Templates[a]; ok {
			e2bErr(w, 409, "alias collides with a built-in template")
			return
		}
	}
	var changed *sandboxTemplateDoc
	ctx, cancel := context.WithTimeout(r.Context(), templateMutationTimeout)
	defer cancel()
	err := h.sbTemplates.DB().WithTx(ctx, func(ctx context.Context) error {
		if err := h.sbTemplates.DB().LockXact(ctx, projectTemplateLock(c.proj.ID)); err != nil {
			return err
		}
		t, err := h.loadTemplate(ctx, c.templates(), chi.URLParam(r, "templateID"))
		if err != nil {
			return err
		}
		if t == nil || t.Internal || t.Deleting {
			return sandbox.ErrNotFound
		}
		var locked sandboxTemplateDoc
		found, err := h.sbTemplates.GetForUpdate(ctx, t.ID, &locked)
		if err != nil {
			return err
		}
		if !found {
			return sandbox.ErrNotFound
		}
		t = &locked
		limit := max(maxTemplateAliases, len(t.Aliases))
		for _, a := range b.Aliases {
			if r.Method == http.MethodDelete {
				t.Aliases = slices.DeleteFunc(t.Aliases, func(n string) bool { return n == a })
				continue
			}
			other, err := h.loadTemplate(ctx, c.templates(), a)
			if err != nil {
				return err
			}
			if other != nil && other.ID != t.ID {
				return errImportConflict
			}
			if a != t.Name && !slices.Contains(t.Aliases, a) {
				t.Aliases = append(t.Aliases, a)
			}
		}
		if len(t.Aliases) > limit {
			return errImportConflict
		}
		changed = t
		_, err = h.sbTemplates.Replace(ctx, t.ID, t)
		return err
	})
	if err != nil {
		if errors.Is(err, sandbox.ErrNotFound) {
			e2bErr(w, 404, "template not found")
		} else if errors.Is(err, errImportConflict) {
			e2bErr(w, 409, "alias collision or alias limit exceeded")
		} else {
			e2bFail(w, err)
		}
		return
	}
	h.templateAudit(c, "CLOUD_RESOURCE_ACTION", "SET_TEMPLATE_ALIASES", changed)
	e2bJSON(w, 200, map[string]any{"aliases": changed.names()})
}

// Serialize ordinary create/build/delete with alias/import reservations too, including absent
// rows. The build handler's active-worker check and pod creation must not race template deletion.
func (h *Handler) e2bTemplateRequestLocked(w http.ResponseWriter, r *http.Request) {
	c := e2bFrom(r)
	if err := h.sandboxUsageGate(r.Context(), c.proj, c.es); err != nil {
		e2bFail(w, err)
		return
	}
	h.withTemplateNameLock(w, r, h.e2bTemplateRequest)
}
func (h *Handler) e2bTemplateBuildLocked(w http.ResponseWriter, r *http.Request) {
	// Build admission commits a durable reservation before touching Kubernetes; an
	// encompassing transaction would hide the fetch token until after pod creation.
	h.e2bTemplateBuild(w, r)
}
func (h *Handler) e2bTemplateDeleteLocked(w http.ResponseWriter, r *http.Request) {
	c := e2bFrom(r)
	t, err := h.loadTemplate(r.Context(), c.templates(), chi.URLParam(r, "templateID"))
	if err != nil || t == nil || t.Internal {
		e2bErr(w, 404, "template not found")
		return
	}
	if name := chi.URLParam(r, "templateID"); name != t.ID && name != t.Name {
		raw, _ := json.Marshal(map[string]any{"aliases": []string{name}})
		req := consoleE2BRequest(r, c, t.ID, "", raw)
		req.Method = http.MethodDelete
		h.e2bTemplateAliases(w, req)
		return
	}
	h.e2bTemplateDelete(w, r)
}
func (h *Handler) withTemplateNameLock(w http.ResponseWriter, r *http.Request, handler http.HandlerFunc) {
	if !h.templatesOn(w) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), templateMutationTimeout)
	defer cancel()
	if err := h.sbTemplates.Ensure(ctx); err != nil {
		e2bFail(w, err)
		return
	}
	// Never publish a successful response until the transaction (including COMMIT)
	// succeeds. In particular, canceled requests must not acknowledge rolled-back work.
	response := newBufferedResponse()
	err := h.sbTemplates.DB().WithTx(ctx, func(ctx context.Context) error {
		if err := h.sbTemplates.DB().LockXact(ctx, projectTemplateLock(e2bFrom(r).proj.ID)); err != nil {
			return err
		}
		handler(response, r.WithContext(ctx))
		return ctx.Err()
	})
	if err != nil {
		e2bFail(w, err)
		return
	}
	response.publish(w)
}
