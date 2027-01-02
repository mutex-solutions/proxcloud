package project

// registry.go — what a project has in the platform's container registry:
//
//	GET    /api/v1/project/{id}/registry                          host, state, usage and quota
//	GET    /api/v1/project/{id}/registry/repositories             the names of its repositories, in pages
//	GET    /api/v1/project/{id}/registry/tags?repository=         the tags of one, and which functions need them
//	DELETE /api/v1/project/{id}/registry/tags?repository=&tag=    one tag, and the image when no other tag names it
//
// and what the platform does with it: the measured usage that the page and the bill read (SyncRegistryUsage), and the
// registry's part of a project's deletion (teardownRegistry). The portal reads and deletes over the registry's public
// host, with a pass that it signs itself. The tokens and the token service are registry_tokens.go.

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/singleflight"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/billingresource"
	"github.com/mutex-solutions/proxcloud/internal/cloud/registry"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/paging"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

const (
	registryReadTimeout    = 30 * time.Second
	registryPingTimeout    = 3 * time.Second
	registryDeleteTimeout  = time.Minute      // it keeps one of the process's few lock connections
	registryCleanupTimeout = 10 * time.Second // bound one candidate, not the whole queue
	registryCleanupBatch   = 128
	registryLockWait       = 15 * time.Second
	registryAtOnce         = 8   // requests of one call that are open to the registry
	registryMaxParts       = 100 // images below one index that are read, at any depth
	// registryDrain is how long after the last right to push a push can still end: a pass holds that long, the front takes
	// its time for both phases of a manifest that came with it, and the minute is for the clocks.
	registryDrain = registry.PassLifetime + 2*registry.WritePhaseTimeout + time.Minute
	// registryPushNote is how long one write of Project.RegistryPushesUntil covers the rights that follow it.
	registryPushNote = time.Minute
	// registryHeldLimit ends the wait for an image without a tag that has a signature inside it. The registry's clean-up
	// takes such an image after 7 days, but never one that names a subject itself, and nothing tells where that one is. It
	// also ends the wait for a manifest that the registry fails on.
	registryHeldLimit = 8 * 24 * time.Hour
	// registryFailuresMax is how many failures the deletion of a project passes over before the registry itself is at fault.
	registryFailuresMax = 8
)

// registryHTTP reaches the registries. A pass is not carried along a redirect: the registry has none.
var registryHTTP = &http.Client{Timeout: registryReadTimeout,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// SetRegistryHTTPForTest replaces the client the registry is reached with.
func (h *Handler) SetRegistryHTTPForTest(c *http.Client) { h.regHTTP = c }

// SetRegistryClockForTest replaces the clock for billing and key caching, not token validation.
func (h *Handler) SetRegistryClockForTest(now func() time.Time) { h.regNow = now }

// registryAccess is what a pass of the portal names. An empty repository is the list of all of them.
func registryAccess(repository string, actions ...string) registry.Access {
	return registry.Access{Type: "repository", Name: repository, Actions: actions}
}

// registryClient is the registry of es. Each request has a new pass of the portal's own for access, so the client serves a
// walk of any length while no pass holds longer than registry.PassLifetime.
func (h *Handler) registryClient(es *externalservice.ExternalService, access ...registry.Access) (*ociRegistry, externalservice.RegistryConfig, error) {
	cfg, err := es.RegistryConfig()
	if err != nil {
		return nil, cfg, fmt.Errorf("provider %s: %w", es.ID, err)
	}
	pass := func() (string, error) {
		pass, _, err := registry.Sign(cfg.SigningKey, registry.Claims{Subject: registry.KindPortal, Audience: cfg.Host, Access: access,
			Portal: registry.PortalClaim{Kind: registry.KindPortal}}, time.Now(), nil)
		return pass, err
	}
	c := registryHTTP
	if h.regHTTP != nil {
		c = h.regHTTP
	}
	return &ociRegistry{base: "https://" + cfg.Host, pass: pass, http: c}, cfg, nil
}

// registryOf is the container registry the project is attached to, one that is not disabled first. nil: it has none.
func (h *Handler) registryOf(ctx context.Context, p *Project, named string, elsewhere []string) (*externalservice.ExternalService, error) {
	var disabled *externalservice.ExternalService
	for _, id := range p.ServiceIDs() {
		if (named != "" && named != id) || slices.Contains(elsewhere, id) {
			continue
		}
		es, err := h.esSvc.Get(ctx, id)
		if errors.Is(err, externalservice.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if es.IsRegistry() {
			if !es.IsDisabled() {
				return es, nil
			}
			disabled = es
		}
	}
	return disabled, nil
}

// registryDown is the answer when the registry fails. What it said goes to the log.
func registryDown(cause error) error {
	return httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable, "The container registry does not answer. Try again later").WithCause(cause)
}

var (
	errNoRegistry        = httpx.NotFound("This project has no container registry")
	errNoRepository      = httpx.NotFound("Repository not found")
	errNoTag             = httpx.NotFound("Tag not found")
	errSeveralRegistries = httpx.BadRequest("This project has several registries. Choose one with x-service-id or ?serviceId=")
)

// registryChoices counts disabled registries too: disabling one must not redirect a write to another.
func (h *Handler) registryChoices(ctx context.Context, p *Project, elsewhere []string) (*externalservice.ExternalService, bool, error) {
	es, err := h.registryOf(ctx, p, "", elsewhere)
	if err != nil || es == nil {
		return nil, false, err
	}
	other, err := h.registryOf(ctx, p, "", append(slices.Clone(elsewhere), es.ID))
	return es, other != nil, err
}

func (h *Handler) registryTarget(r *http.Request, p *Project) (*externalservice.ExternalService, error) {
	named, err := namedService(r, p)
	if err != nil {
		return nil, err
	}
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		_, elsewhere, err := h.listLocation(r, p)
		if err != nil {
			return nil, err
		}
		return h.registryOf(r.Context(), p, named, elsewhere)
	}
	elsewhere, err := h.registryWriteLocation(r, p, named)
	if err != nil {
		return nil, err
	}
	if named != "" {
		return h.registryOf(r.Context(), p, named, elsewhere)
	}
	es, several, err := h.registryChoices(r.Context(), p, elsewhere)
	if err == nil && several {
		return nil, errSeveralRegistries
	}
	return es, err
}

func (h *Handler) registryWriteLocation(r *http.Request, p *Project, named string) ([]string, error) {
	q := r.URL.Query()
	if !q.Has("location") {
		return nil, nil
	}
	providers, err := h.projectProviders(r, p)
	if err != nil {
		return nil, err
	}
	registries := 0
	for _, es := range providers {
		if es.IsRegistry() {
			registries++
		}
	}
	if registries < 2 && r.Method == http.MethodPost {
		return nil, nil // token and cluster login creation did not use location for a single registry
	}
	at := q.Get("location")
	if at == "" || !slices.ContainsFunc(providers, func(es projectProvider) bool { return es.location == at }) {
		return nil, httpx.BadRequest("location must be the id of a Proxmox service of this project")
	}
	if registries < 2 {
		return otherLocations(providers, at), nil // keep the original tag delete filter for a single registry
	}
	// A location selects only its own registries, disabled or not. An unlocated registry needs a service ID.
	var elsewhere []string
	for _, es := range providers {
		if es.location != at && !(es.location == "" && es.ID == named) {
			elsewhere = append(elsewhere, es.ID)
		}
	}
	return elsewhere, nil
}

func (h *Handler) projectRegistry(w http.ResponseWriter, r *http.Request, perm string) (*user.User, *Project, *externalservice.ExternalService, bool) {
	u, ok := h.principal(w, r)
	if !ok {
		return nil, nil, nil, false
	}
	p, ok := h.project(w, r, u, perm)
	if !ok {
		return nil, nil, nil, false
	}
	es, err := h.registryTarget(r, p)
	if err == nil && es == nil {
		err = errNoRegistry
	}
	if err != nil {
		h.fail(w, err)
		return nil, nil, nil, false
	}
	return u, p, es, true
}

// ---- usage -------------------------------------------------------------------------------------

// registryUsedBytes is what a REGISTRY row holds: what the project had stored when it was last measured.
func registryUsedBytes(row *cloud.CloudResource) int64 {
	n, _ := row.Data["usedBytes"].(float64) // a row read from the database: its numbers are JSON's
	return int64(n)
}

// registryGet: a project that has stored nothing yet has no row, and nothing used.
func (h *Handler) registryGet(w http.ResponseWriter, r *http.Request) {
	_, p, es, ok := h.projectRegistry(w, r, rbac.ProjectCloudResourceRead)
	if !ok {
		return
	}
	ctx := r.Context()
	reg, cfg, err := h.registryClient(es)
	if err != nil {
		h.fail(w, err)
		return
	}
	row, err := h.cloud.FindByServiceIDAndExternalID(ctx, es.ID, p.ID)
	if err != nil {
		h.fail(w, err)
		return
	}
	// A mirror left from before the operator switched mirrors off must stay
	// removable: its cache is still stored and billed.
	mirrors := cfg.Mirrors.Enabled
	if !mirrors {
		rows, err := projectMirrors(ctx, h.cloud.DB(), es.ID, p.ID)
		if err != nil {
			h.fail(w, err)
			return
		}
		mirrors = len(rows) > 0
	}
	view := struct {
		Host                  string `json:"host"`
		Prefix                string `json:"prefix"`
		State                 string `json:"state"`
		UsedBytes             int64  `json:"usedBytes"`
		TemplateBytes         any    `json:"templateBytes,omitempty"`
		RetainedTemplateBytes any    `json:"retainedTemplateBytes,omitempty"`
		UsageStale            bool   `json:"usageStale,omitempty"`
		MeasuredAt            any    `json:"measuredAt,omitempty"`
		QuotaGiB              int64  `json:"quotaGiB"`
		Functions             bool   `json:"functions"` // the project's functions can run its images
		Mirrors               bool   `json:"mirrors,omitempty"`
	}{Host: cfg.Host, Prefix: p.ID, State: "READY", QuotaGiB: cfg.QuotaBytes >> 30, Functions: cfg.Functions, Mirrors: mirrors}
	if row != nil {
		view.UsedBytes, view.MeasuredAt = registryUsedBytes(row), row.Data["measuredAt"]
		view.TemplateBytes, view.RetainedTemplateBytes = row.Data["templateBytes"], row.Data["retainedTemplateBytes"]
		if raw, ok := view.MeasuredAt.(string); ok {
			if at, err := time.Parse(time.RFC3339Nano, raw); err == nil {
				view.UsageStale = time.Since(at) > 15*time.Minute
			}
		}
	}
	ping, cancel := context.WithTimeout(ctx, registryPingTimeout)
	defer cancel()
	if _, err := reg.head(ping, http.MethodGet, "/v2/"); err != nil {
		slog.Warn("container registry does not answer", "serviceId", es.ID, "err", err)
		view.State = "UNAVAILABLE"
	}
	httpx.OK(w, view)
}

// SyncRegistryUsage reads from each container registry what every project has stored there into the projects' REGISTRY
// rows (scheduled every 5 minutes, as often as the registry measures itself). A read that fails changes nothing: the page
// and the bill go on with the last value. The same run finishes the deletes that the registry failed on (registryCleanup),
// and takes the tags of failed and forgotten deployments away (releasePins). A registry whose images a Remove deleted is
// not asked: its rows, and the deletes that were left, ended with the Remove.
func (h *Handler) SyncRegistryUsage(ctx context.Context) {
	services, err := h.esSvc.ListByType(ctx, externalservice.TypeCloud)
	if err != nil {
		slog.Error("registry usage: list providers", "err", err)
		return
	}
	for i := range services {
		if es := &services[i]; es.IsRegistry() { // a disabled one too: what is stored stays stored
			if _, gone := es.DataGoneSince(); gone {
				continue
			}
			if err := h.syncRegistryUsage(ctx, es); err != nil {
				slog.Error("registry usage: the last values stay", "serviceId", es.ID, "err", err)
			}
			if err := h.finishRegistryCleanups(ctx, es); err != nil {
				slog.Error("container registry: images whose last tag was deleted are left for the next run", "serviceId", es.ID, "err", err)
			}
		}
	}
	h.releasePins(ctx) // also those of a registry whose provider is gone
	h.retireFunctionBuildTags(ctx)
	h.syncRegistryActivity(ctx, services)
	h.finishMirrorRemovals(ctx, services)
}

func (h *Handler) syncRegistryUsage(ctx context.Context, es *externalservice.ExternalService) error {
	reg, cfg, err := h.registryClient(es)
	if err != nil {
		return err
	}
	var usage struct {
		MeasuredAt time.Time                   `json:"measuredAt"`
		Projects   map[string]int64            `json:"projects"`
		Templates  map[string]map[string]int64 `json:"templates"`
	}
	if _, err := reg.getJSON(ctx, "/usage", "", &usage); err != nil {
		return err
	}
	if usage.MeasuredAt.IsZero() || usage.Projects == nil {
		return errors.New("the registry's answer is no usage")
	}
	clock := time.Now
	if h.regNow != nil {
		clock = h.regNow
	}
	// The size is billed from at on, not from when it was measured: that can be minutes ago, on the other side of an hour that
	// is charged already, and a charge that runs late has to find the sizes that one on time found. So at is read when the
	// row can be written, with the lock held: whoever waits for that lock can wait past the end of an hour.
	// Validate the whole sample before storing any sizes. Unknown repositories
	// are still charged; only positively retired, unreferenced shares are excluded.
	for project, shares := range usage.Templates {
		if _, _, err := measuredTemplateBytes(project, usage.Projects[project], shares, nil, nil); err != nil {
			return err
		}
	}
	for _, used := range usage.Projects {
		if used < 0 {
			return errors.New("negative registry byte count")
		}
	}
	type shares struct{ template, retained int64 }
	classified := map[string]shares{}
	for id, repos := range usage.Templates {
		t, r, err := h.registryTemplateUsage(ctx, cfg.Host, es.ID, id, usage.MeasuredAt, usage.Projects[id], repos)
		if err != nil {
			return err
		}
		classified[id] = shares{t, r}
	}
	data := func(projectID string, before map[string]any, at time.Time) map[string]any {
		used, s := usage.Projects[projectID], classified[projectID]
		return map[string]any{"name": "Container registry", "usedBytes": used, "measuredAt": usage.MeasuredAt.UTC().Format(time.RFC3339Nano),
			"templateBytes": s.template, "retainedTemplateBytes": s.retained, "billableBytes": used - s.retained,
			"sizes": billingresource.RegistrySizes(before["sizes"], used-s.retained, at)}
	}
	rows, err := h.cloud.FindByServiceAndType(ctx, es.ID, cloud.TypeRegistry)
	if err != nil {
		return err
	}
	db := h.cloud.DB()
	var errs []error
	known := map[string]bool{}
	for i := range rows { // a project that the answer leaves out has nothing stored any more
		known[rows[i].ProjectID] = true
		errs = append(errs, db.WithTx(ctx, func(ctx context.Context) error {
			if current, err := h.esSvc.LockBillingProvider(ctx, es); err != nil || !current {
				return err
			}
			var row cloud.CloudResource
			if found, err := db.C("cloudResource").GetForUpdate(ctx, rows[i].ID, &row); err != nil || !found {
				return err
			}
			if raw, ok := row.Data["measuredAt"].(string); ok {
				if last, err := time.Parse(time.RFC3339Nano, raw); err == nil && usage.MeasuredAt.Before(last) {
					return nil
				}
			}
			at := clock().UTC()
			row.Data, row.UpdatedAt = data(row.ProjectID, row.Data, at), &at
			_, err := h.cloud.Update(ctx, &row)
			return err
		}))
	}
	for id, bytes := range usage.Projects {
		if !known[id] && bytes > 0 {
			errs = append(errs, h.newRegistryRow(ctx, es, id, func() (map[string]any, time.Time) {
				at := clock().UTC()
				return data(id, nil, at), at
			}))
		}
	}
	return errors.Join(errs...)
}

// newRegistryRow begins a project's row, and with it its bill, with the first bytes it has stored. The project is read
// under its row lock: once its deletion has begun nothing comes back for a new row. first is asked under that lock for what
// the row begins with and when, so that the row is not older than its first size.
func (h *Handler) newRegistryRow(ctx context.Context, es *externalservice.ExternalService, projectID string, first func() (map[string]any, time.Time)) error {
	db := h.cloud.DB()
	return db.WithTx(ctx, func(ctx context.Context) error {
		var p Project
		found, err := db.C("project").GetForUpdate(ctx, projectID, &p)
		if err != nil || !found || !p.HasService(es.ID) || p.Deleting() {
			return err
		}
		if current, err := h.esSvc.LockBillingProvider(ctx, es); err != nil || !current {
			return err
		}
		data, at := first()
		_, err = h.cloud.InsertIfAbsent(ctx, &cloud.CloudResource{ProjectID: projectID, ServiceID: es.ID, Region: es.CephRegion(),
			Type: cloud.TypeRegistry, ExternalID: projectID, Data: data, CreatedAt: &at, UpdatedAt: &at})
		return err
	})
}

// ---- repositories and tags ---------------------------------------------------------------------

// registryRepositories lists the names without the project's part, sorted; ?after= is the last name of the page before.
func (h *Handler) registryRepositories(w http.ResponseWriter, r *http.Request) {
	_, p, es, ok := h.projectRegistry(w, r, rbac.ProjectCloudResourceRead)
	if !ok {
		return
	}
	page, ok := paging.FromRequest(w, r)
	if !ok {
		return
	}
	names, err := h.listedRepositories(r.Context(), es, p.ID)
	if err != nil {
		h.fail(w, registryDown(err))
		return
	}
	total, offset := int64(len(names)), int64(0)
	rest := []string{} // an empty list, not null
	for _, name := range names {
		if name > page.After {
			rest = append(rest, name)
		}
	}
	slices.Sort(rest)
	out := httpx.Paging{Limit: &page.Limit, Offset: &offset, Total: &total}
	if len(rest) > page.Limit {
		rest = rest[:page.Limit]
		out.NextMarker = &rest[page.Limit-1]
	}
	httpx.Page(w, rest, out)
}

type registryCatalog struct {
	byProject map[string][]string
	expires   time.Time
}

type registryCatalogs struct {
	byRegistry sync.Map
	refresh    singleflight.Group
}

// Only the listing uses a shared snapshot. Decisions about publishing or removing images use fresh reads.
func (h *Handler) listedRepositories(ctx context.Context, es *externalservice.ExternalService, projectID string) ([]string, error) {
	reg, _, err := h.registryClient(es, registryAccess("", "pull"))
	if err != nil {
		return nil, err
	}
	key := es.ID + "\x00" + reg.base
	cached := func() *registryCatalog {
		if v, ok := h.regCatalog.byRegistry.Load(key); ok && time.Now().Before(v.(*registryCatalog).expires) {
			return v.(*registryCatalog)
		}
		return nil
	}
	if c := cached(); c != nil {
		return c.byProject[projectID], nil
	}
	result := h.regCatalog.refresh.DoChan(key, func() (any, error) {
		if c := cached(); c != nil {
			return c, nil
		}
		// A caller that leaves must not cancel the other listings.
		read, cancel := context.WithTimeout(context.Background(), registryReadTimeout)
		defer cancel()
		names, err := reg.repos(read, "")
		if err != nil {
			return nil, err
		}
		byProject := make(map[string][]string)
		for _, full := range names {
			if project, name, ok := strings.Cut(full, "/"); ok {
				byProject[project] = append(byProject[project], name)
			}
		}
		const ttl = 10 * time.Second
		c := &registryCatalog{byProject: byProject, expires: time.Now().Add(ttl)}
		h.regCatalog.byRegistry.Store(key, c)
		time.AfterFunc(ttl, func() { h.regCatalog.byRegistry.CompareAndDelete(key, c) })
		return c, nil
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case r := <-result:
		if r.Err != nil {
			return nil, r.Err
		}
		return r.Val.(*registryCatalog).byProject[projectID], nil
	}
}

// projectRepositories are the project's repositories with their full names, read without the listing cache.
func (h *Handler) projectRepositories(ctx context.Context, es *externalservice.ExternalService, projectID string) ([]string, error) {
	reg, _, err := h.registryClient(es, registryAccess("", "pull"))
	if err != nil {
		return nil, err
	}
	return reg.repos(ctx, projectID+"/")
}

type registryTag struct{ name, digest string }

// tagged reads which digest each tag of a repository names. A tag that goes meanwhile is left out.
func (o *ociRegistry) tagged(ctx context.Context, repo string) ([]registryTag, error) {
	names, err := o.tagNames(ctx, repo)
	if err != nil {
		return nil, err
	}
	digests, err := o.manifestDigests(ctx, repo, names)
	if err != nil {
		return nil, err
	}
	out := make([]registryTag, 0, len(names))
	for i, tag := range names {
		if digests[i] != "" {
			out = append(out, registryTag{tag, digests[i]})
		}
	}
	return out, nil
}

func (o *ociRegistry) tagNames(ctx context.Context, repo string) ([]string, error) {
	var list struct {
		Tags []string `json:"tags"`
	}
	_, err := o.getJSON(ctx, "/v2/"+repo+"/tags/list", "", &list)
	return slices.DeleteFunc(list.Tags, func(tag string) bool { return !registry.ValidTag(tag) }), err
}

// completeTagNames is for deletion decisions, where a partial list is not evidence of absence.
func (o *ociRegistry) completeTagNames(ctx context.Context, repo string) ([]string, error) {
	var list struct {
		Name string   `json:"name"`
		Tags []string `json:"tags"`
	}
	hdr, err := o.getJSON(ctx, "/v2/"+repo+"/tags/list", "", &list)
	if err != nil {
		return nil, err
	}
	if list.Name != repo || len(hdr.Values("Link")) != 0 || slices.ContainsFunc(list.Tags, func(tag string) bool { return !registry.ValidTag(tag) }) {
		return nil, errors.New("incomplete registry tag listing")
	}
	return list.Tags, nil
}

// manifestDigests returns one digest per validated tag or digest, empty for a 404.
func (o *ociRegistry) manifestDigests(ctx context.Context, repo string, refs []string) ([]string, error) {
	digests := make([]string, len(refs))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(registryAtOnce)
	for i, ref := range refs {
		g.Go(func() error {
			hdr, err := o.head(gctx, http.MethodHead, "/v2/"+repo+"/manifests/"+ref)
			if isOCIStatus(err, http.StatusNotFound) {
				return nil
			}
			if err == nil && !registryDigestRe.MatchString(hdr.Get("Docker-Content-Digest")) {
				err = fmt.Errorf("registry: no digest for %s:%s", repo, ref)
			}
			digests[i] = hdr.Get("Docker-Content-Digest")
			return err
		})
	}
	return digests, g.Wait()
}

// registryDigestRe is a digest that can stand in a path: what an image index names comes from whoever pushed it.
var registryDigestRe = regexp.MustCompile(`^[a-z0-9]+:[0-9a-f]{32,128}$`)

// registryImage is what an image's manifest says.
type registryImage struct {
	digests []string   // its own and those of the images below an index, at any depth, each before what is below it
	partial bool       // there are more below than registryMaxParts: digests does not hold them all
	size    *int64     // configuration and layers, a layer that several platforms share once; nil: not known
	created *time.Time // the date in the image; nil: none
}

// registryImages keeps what was read of an image by its digest, whose content never changes.
type registryImages struct {
	mu sync.Mutex
	m  map[string]registryImage
}

const registryImagesMax = 10000

func (c *registryImages) get(digest string) (registryImage, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	im, ok := c.m[digest]
	return im, ok
}

func (c *registryImages) put(digest string, im registryImage) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil || len(c.m) >= registryImagesMax {
		c.m = map[string]registryImage{}
	}
	c.m[digest] = im
}

type ociDescriptor struct {
	Digest string `json:"digest"`
	Size   int64  `json:"size"`
}

type ociManifest struct {
	Config    ociDescriptor   `json:"config"`
	Layers    []ociDescriptor `json:"layers"`
	Manifests []ociDescriptor `json:"manifests"` // of an index
}

// registryImage reads an image, with everything below an index. Its date is that of the first platform. A part that is
// missing (an index may name images that were never pushed) leaves the size out. With a part that the registry fails
// on, or a manifest with a field of another type than an image has it, the answer is that failure and the digests all the same.
func (h *Handler) registryImage(ctx context.Context, reg *ociRegistry, repo, digest string) (registryImage, error) {
	if im, ok := h.regImages.get(digest); ok {
		return im, nil
	}
	var im registryImage
	var images []ociManifest
	var broken error
	whole, seen := true, map[string]bool{digest: true}
	var read func(string) error
	read = func(d string) error {
		var m ociManifest
		_, err := reg.getJSON(ctx, "/v2/"+repo+"/manifests/"+d, manifestAccept, &m)
		switch {
		case d != digest && isOCIStatus(err, http.StatusNotFound):
			whole, err = false, nil
		case d != digest && isOCIStatus(err, http.StatusInternalServerError):
			broken, err = err, nil
		default: // the registry passes over a field that means nothing in this kind of manifest, and the rest of it is read
			if _, ok := errors.AsType[*json.UnmarshalTypeError](err); ok {
				broken, err = err, nil
			}
		}
		if err != nil {
			return err
		}
		images = append(images, m)
		for _, part := range m.Manifests {
			switch {
			case seen[part.Digest]:
			case !registryDigestRe.MatchString(part.Digest):
				whole = false
			case len(seen) > registryMaxParts:
				whole, im.partial = false, true
			default:
				seen[part.Digest] = true
				if err := read(part.Digest); err != nil {
					return err
				}
			}
		}
		im.digests = append(im.digests, d) // behind all that is below it
		return nil
	}
	if err := read(digest); err != nil {
		return registryImage{}, err
	}
	slices.Reverse(im.digests)
	if broken != nil {
		return registryImage{digests: im.digests}, broken
	}
	blobs, size := map[string]bool{}, int64(0)
	for _, m := range images {
		for _, d := range append(m.Layers, m.Config) {
			if d.Digest == "" || blobs[d.Digest] {
				continue
			}
			blobs[d.Digest] = true
			size += max(d.Size, 0)
		}
	}
	if whole && size >= 0 {
		im.size = &size
	}
	for _, m := range images {
		if !registryDigestRe.MatchString(m.Config.Digest) {
			continue
		}
		var config struct {
			Created *time.Time `json:"created"`
		}
		if _, err := reg.getJSON(ctx, "/v2/"+repo+"/blobs/"+m.Config.Digest, "", &config); err != nil {
			slog.Debug("container registry: read an image's configuration", "repository", repo, "err", err)
			whole = false // not kept: it may be read the next time
		} else if config.Created != nil && !config.Created.IsZero() {
			im.created = config.Created
		}
		break
	}
	if whole {
		h.regImages.put(digest, im)
	}
	return im, nil
}

// registryNeed is an image of the project's registry that a deployment of a function needs: by its tag, or by a digest
// (then tag is "").
type registryNeed struct{ repository, tag, digest, function, importAttempt string }

// of reports that the need is for this tag, or for the image it names or a part of it (a rollback names one platform's).
func (n registryNeed) of(repository string, tag registryTag, im registryImage) bool {
	if n.repository != repository {
		return false
	}
	return n.tag != "" && n.tag == tag.name || n.digest != "" && (n.digest == tag.digest || slices.Contains(im.digests, n.digest))
}

// registryNeeds are the images that the project's functions need: what serves or is being rolled out is pulled at every
// start by the reference it was deployed with, and each deployment that served can be rolled back to (rollbackImage).
func (h *Handler) registryNeeds(ctx context.Context, host, projectID string) ([]registryNeed, error) {
	out, err := h.importRegistryNeeds(ctx, host, projectID)
	if err != nil || h.fns == nil || h.fnDeps == nil {
		return out, err
	}
	var fns []functionDoc
	var deps []functionDeployment
	if err := h.fns.Find(ctx, pgdoc.M{"projectId": projectID}, &fns); err != nil {
		return nil, err
	}
	if err := h.fnDeps.Find(ctx, pgdoc.M{"projectId": projectID, "state": pgdoc.M{"$ne": depFailed}, "unpin": nil}, &deps); err != nil {
		return nil, err
	}
	names := map[string]string{}
	for i := range fns {
		names[fns[i].ID] = fns[i].Name
	}
	for i := range deps {
		images := []string{rollbackImage(&deps[i])}
		if deps[i].State != depSuperseded {
			images = append(images, deps[i].Image)
		}
		for _, image := range images {
			n, ok := registryReference(host, image)
			if n.function = names[deps[i].FunctionID]; ok && n.function != "" {
				out = append(out, n)
			}
		}
	}
	return out, nil
}

// registryReference reads an image reference in the registry of this host, with or without the port of HTTPS. A digest
// decides, whatever tag stands beside it.
func registryReference(host, image string) (n registryNeed, ok bool) {
	server, rest, _ := strings.Cut(image, "/")
	if !strings.EqualFold(strings.TrimSuffix(server, ":443"), strings.TrimSuffix(host, ":443")) {
		return n, false
	}
	n.repository, n.digest, _ = strings.Cut(rest, "@")
	n.repository, n.tag, _ = strings.Cut(n.repository, ":")
	switch {
	case n.digest != "":
		n.tag = ""
	case n.tag == "":
		n.tag = "latest"
	}
	return n, n.repository != ""
}

// registryTags: size and creation time come from the image; pushes and pulls from the front.
func (h *Handler) registryTags(w http.ResponseWriter, r *http.Request) {
	_, p, es, ok := h.projectRegistry(w, r, rbac.ProjectCloudResourceRead)
	if !ok {
		return
	}
	repo := p.ID + "/" + r.URL.Query().Get("repository")
	if !registry.InProject(p.ID, repo) {
		h.fail(w, errNoRepository)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), registryReadTimeout)
	defer cancel()
	reg, cfg, err := h.registryClient(es, registryAccess(repo, "pull"))
	if err != nil {
		h.fail(w, err)
		return
	}
	needs, err := h.registryNeeds(ctx, cfg.Host, p.ID)
	if err != nil {
		h.fail(w, err)
		return
	}
	type view struct {
		registryTagDates
		image       registryImage
		Name        string     `json:"name"`
		Digest      string     `json:"digest"`
		SizeBytes   *int64     `json:"sizeBytes"`
		CreatedAt   *time.Time `json:"createdAt"`
		UsedBy      []string   `json:"usedBy,omitempty"`
		ImportHolds []string   `json:"importHolds,omitempty"`
	}
	tags, err := reg.tagged(ctx, repo)
	if isOCIStatus(err, http.StatusNotFound) {
		h.fail(w, errNoRepository)
		return
	}
	out := make([]view, len(tags))
	if err == nil {
		g, gctx := errgroup.WithContext(ctx)
		g.SetLimit(registryAtOnce)
		for i, tag := range tags {
			g.Go(func() error {
				im, err := h.registryImage(gctx, reg, repo, tag.digest)
				if err != nil && !isOCIStatus(err, http.StatusNotFound) {
					return err
				}
				v := view{Name: tag.name, Digest: tag.digest, SizeBytes: im.size, CreatedAt: im.created, image: im}
				for _, n := range needs {
					if n.of(repo, tag, im) {
						if n.importAttempt == "" {
							v.UsedBy = append(v.UsedBy, n.function)
						} else {
							v.ImportHolds = append(v.ImportHolds, n.importAttempt)
						}
					}
				}
				slices.Sort(v.UsedBy)
				v.UsedBy = slices.Compact(v.UsedBy)
				slices.Sort(v.ImportHolds)
				out[i] = v
				return nil
			})
		}
		err = g.Wait()
	}
	if err != nil {
		h.fail(w, registryDown(err))
		return
	}
	// Live images come first. Only spend spare request time on optional dates.
	if end, _ := ctx.Deadline(); len(out) > 0 && time.Until(end) > registryPingTimeout {
		if dates, err := h.registryDates(ctx, es.ID, repo); err != nil {
			slog.Warn("registry activity: read tag dates", "serviceId", es.ID, "err", err)
		} else if dates.since != nil {
			for i, tag := range tags {
				out[i].registryTagDates = dates.of(tag, out[i].image)
			}
		}
	}
	httpx.OK(w, out)
}

// ---- delete ------------------------------------------------------------------------------------

// withRegistryLock runs fn while nothing else of the portal deletes in the project's registry. Whatever gives an image a
// tag to keep it has to hold it too: a delete looks which tags name an image, and then deletes the image. It asks again
// and again in place of waiting in the database, where each one that waits holds a connection.
func (h *Handler) withRegistryLock(ctx context.Context, projectID string, fn func() error) error {
	for end := time.Now().Add(registryLockWait); ; {
		got, err := h.cloud.DB().WithAdvisoryLock(ctx, "registry:"+projectID, true, fn)
		if got || err != nil {
			return err
		}
		if time.Now().After(end) {
			return conflict("Another change of this project's registry is running. Try again")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// registryTagDelete deletes a tag, and the image when no other tag names it: else the image would fill the quota until the
// registry's clean-up takes images without a tag. cleanupPending: the registry failed on the way, and the image, or a part
// of it, is left to the next run of the usage job.
func (h *Handler) registryTagDelete(w http.ResponseWriter, r *http.Request) {
	u, p, es, ok := h.projectRegistry(w, r, rbac.ProjectCloudResourceManage)
	if !ok {
		return
	}
	name, tag := r.URL.Query().Get("repository"), r.URL.Query().Get("tag")
	repo := p.ID + "/" + name
	switch {
	case !registry.InProject(p.ID, repo):
		h.fail(w, errNoRepository)
		return
	case !registry.ValidTag(tag):
		h.fail(w, errNoTag)
		return
	case strings.HasPrefix(name+"/", registry.FunctionsPath):
		h.fail(w, httpx.Forbidden("Images in "+registry.FunctionsPath+" are the platform's: its builds write them, and they cannot be deleted here"))
		return
	case strings.HasPrefix(tag, registry.PinPrefix):
		h.fail(w, httpx.Forbidden("Tags that begin with "+registry.PinPrefix+" are the platform's: they keep the images of deployments"))
		return
	}
	// Not the client's to abandon between the tag and the image.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), registryDeleteTimeout)
	defer cancel()
	var digest string
	var out struct {
		ImageDeleted   bool `json:"imageDeleted"`
		CleanupPending bool `json:"cleanupPending"`
	}
	if err := h.withRegistryLock(ctx, p.ID, func() (err error) {
		digest, out.ImageDeleted, out.CleanupPending, err = h.deleteRegistryTag(ctx, es, p.ID, repo, tag)
		return err
	}); err != nil {
		h.fail(w, err)
		return
	}
	ev := registryAudit(u, p, audit.ActionDelete)
	ev.ResourceMetadata = map[string]any{"field": "registryTag", "repository": name, "tag": tag, "digest": digest,
		"imageDeleted": out.ImageDeleted, "cleanupPending": out.CleanupPending}
	h.audit.LogAsync(ev)
	httpx.OK(w, out)
}

// deleteRegistryTag runs under the registry lock. An image that a function needs keeps its tags: another tag that names it
// too would not hold it, as the next push can move that one.
func (h *Handler) deleteRegistryTag(ctx context.Context, es *externalservice.ExternalService, projectID, repo, name string) (digest string, imageDeleted, pending bool, err error) {
	if deleting, err := h.deletionRuns(ctx, projectID); err != nil {
		return "", false, false, err
	} else if deleting {
		return "", false, false, conflict("This project is being deleted, with its images")
	}
	reg, cfg, err := h.registryClient(es, registryAccess(repo, "pull", "delete"))
	if err != nil {
		return "", false, false, err
	}
	tags, err := reg.tagged(ctx, repo)
	if isOCIStatus(err, http.StatusNotFound) {
		return "", false, false, errNoRepository
	}
	if err != nil {
		return "", false, false, registryDown(err)
	}
	i := slices.IndexFunc(tags, func(t registryTag) bool { return t.name == name })
	if i < 0 {
		return "", false, false, errNoTag
	}
	tag := tags[i]
	needs, err := h.registryNeeds(ctx, cfg.Host, projectID)
	if err != nil {
		return "", false, false, err
	}
	im, err := h.registryImage(ctx, reg, repo, tag.digest)
	if err != nil {
		return "", false, false, registryDown(err)
	}
	for _, n := range needs {
		if n.importAttempt != "" && (n.of(repo, tag, im) || im.partial && n.repository == repo) {
			return "", false, false, conflict("Sandbox import " + n.importAttempt + " is holding this image. Nothing was deleted")
		}
		if n.of(repo, tag, im) {
			return "", false, false, conflict("Function " + n.function +
				" needs this image: it runs it, or can be rolled back to it. Nothing was deleted")
		}
		if im.partial && n.repository == repo && n.digest != "" {
			return "", false, false, conflict(fmt.Sprintf(
				"This image holds more than %d others, too many to look for the one that function %s needs. Nothing was deleted", registryMaxParts, n.function))
		}
	}
	before, err := lifecycleClock(ctx, h.cloud.DB())
	if err != nil {
		return "", false, false, err
	}
	if strings.HasPrefix(repo, projectID+"/mirror/") {
		rows, err := projectMirrors(ctx, h.cloud.DB(), es.ID, projectID)
		if err != nil {
			return "", false, false, err
		}
		for _, m := range rows {
			if registry.MirrorName(projectID, repo, []string{m.Host}) != "" {
				if err := h.removeMirrorTag(ctx, es.ID, repo, tag, reg, before); err != nil {
					return "", false, false, err
				}
				return tag.digest, false, false, nil
			}
		}
	}
	c := registryCleanup{ID: es.ID + "/" + repo + "@" + tag.digest, ProjectID: projectID, ServiceID: es.ID, Repository: repo, Digests: im.digests, CreatedAt: before}
	if err := h.registryCleanups().Upsert(ctx, c.ID, c); err != nil {
		return "", false, false, err
	}
	if err := reg.remove(ctx, repo, tag.name); err != nil {
		// The record stays: the tag may be gone although the answer was lost. The next run finds the tag and forgets the
		// record. If a push has moved the tag to another image by then, the run deletes this one, as was asked.
		return "", false, false, registryDown(err)
	}
	// The tag is gone, so from here on it is a success.
	// A stale name would take a keepNewest slot until the daily inventory.
	// Keep the old digest for gap detection. The next push replaces the row.
	if _, err := h.cloud.DB().C("registry_tags").SetFields(ctx, pgdoc.M{
		"_id": es.ID + "/" + repo + ":" + tag.name, "pushedAt": pgdoc.M{"$lte": before},
	}, pgdoc.M{"removed": true}, nil); err != nil {
		slog.Warn("registry activity: mark deleted tag", "repository", repo, "tag", tag.name, "err", err)
	}
	imageDeleted, err = h.cleanRegistryImage(ctx, reg, cfg.Host, &c)
	if err != nil {
		slog.Warn("container registry: the tag is deleted, its image is left to the next run", "repository", repo, "digest", tag.digest, "err", err)
	}
	return tag.digest, imageDeleted, err != nil, nil
}

// registryCleanup is an image to delete because its last tag went. It is written before the tag goes: without a tag nothing
// in the registry tells which image that was.
type registryCleanup struct {
	ID                   string    `json:"id"` // <provider>/<repository>@<digest>, or :<tag>
	ProjectID            string    `json:"projectId"`
	ServiceID            string    `json:"serviceId"`
	Repository           string    `json:"repository"`
	Digests              []string  `json:"digests"`       // registryImage.digests
	Tag                  string    `json:"tag,omitempty"` // of a manifest that the registry fails on: no digest is known
	CreatedAt            time.Time `json:"createdAt"`
	FunctionRegistryHost string    `json:"functionRegistryHost,omitempty"` // set only for build-owned images
}

func (h *Handler) registryCleanups() *pgdoc.Store { return h.cloud.DB().C("registry_cleanups") }

func (h *Handler) registryTeardowns() *pgdoc.Store { return h.cloud.DB().C(registry.TeardownCleanups) }

// deletionRuns is asked under the registry lock before a registryCleanup is written or forgotten: teardownRegistry takes
// that lock once when it begins, and from then on the project's rows are its own.
func (h *Handler) deletionRuns(ctx context.Context, projectID string) (bool, error) {
	return h.cloud.DB().C("project").Exists(ctx, pgdoc.M{"_id": projectID, "status": StatusDeleteInProgress})
}

// cleanRegistryImage runs under the registry lock. It deletes the image with its parts, unless a tag names it again or a
// function has come to need it, and forgets c. The parts go too: once the index is gone nothing names them, and their layers
// would fill the quota until the registry's clean-up takes images without a tag.
func (h *Handler) cleanRegistryImage(ctx context.Context, reg *ociRegistry, host string, c *registryCleanup) (deleted bool, err error) {
	names, err := reg.completeTagNames(ctx, c.Repository)
	if isOCIStatus(err, http.StatusNotFound) {
		// A removed repository needs no cleanup. A missing listing alone does not prove that.
		digests, err := reg.manifestDigests(ctx, c.Repository, c.Digests)
		if err != nil {
			return false, err
		}
		if slices.ContainsFunc(digests, func(d string) bool { return d != "" }) {
			return false, errors.New("registry manifest exists without a repository listing")
		}
		_, err = h.registryCleanups().DeleteByID(ctx, c.ID)
		return false, err
	}
	if err != nil {
		return false, err
	}
	digests, err := reg.manifestDigests(ctx, c.Repository, names)
	if err != nil {
		return false, err
	}
	if slices.Contains(digests, "") {
		return false, errors.New("registry tag could not be resolved")
	}
	needs, err := h.registryNeeds(ctx, host, c.ProjectID)
	if err != nil {
		return false, err
	}
	named := func(digest string) bool { return slices.Contains(digests, digest) }
	tags := make([]registryTag, len(names))
	for i, tag := range names {
		tags[i] = registryTag{tag, digests[i]}
	}
	if slices.ContainsFunc(needs, func(n registryNeed) bool {
		return n.importAttempt != "" && n.repository == c.Repository && slices.Contains(c.Digests, n.digest)
	}) {
		return false, nil
	}
	if !named(c.Digests[0]) && !slices.ContainsFunc(needs, func(n registryNeed) bool {
		return n.repository == c.Repository && slices.Contains(c.Digests, n.digest)
	}) {
		for i, digest := range c.Digests {
			if named(digest) {
				continue
			}
			gone, err := reg.removeImage(ctx, c.Repository, digest)
			if err != nil {
				return deleted, err
			}
			deleted = deleted || i == 0 && gone
			if !gone {
				continue // a part of another image: what is attached to it stays too
			}
			if err := reg.removeReferrers(ctx, c.Repository, digest, func() ([]registryTag, error) { return tags, nil }); err != nil {
				return deleted, err
			}
		}
	}
	_, err = h.registryCleanups().DeleteByID(ctx, c.ID)
	return deleted, err
}

// removeImage deletes an image by its digest. One that is a part of another image stays: the registry refuses it.
func (o *ociRegistry) removeImage(ctx context.Context, repo, digest string) (gone bool, err error) {
	err = o.remove(ctx, repo, digest)
	if isOCIStatus(err, http.StatusMethodNotAllowed) {
		return false, nil
	}
	return err == nil, err
}

// removeReferrers deletes what is attached to an image that is gone from repo: the signatures, SBOMs and other artifacts
// whose manifest names it as its subject, and what is attached to those. Zot keeps every manifest with a subject, whether
// the subject exists or not. Its own switch for them (deleteReferrers) stays off: it would also take the tags of cosign's
// older form (sha256-<digest>.sig) from a repository kept for signatures alone, whose images live in another one.
// One that has a tag is an image of its own and stays. The deepest go first, so that a run that fails can be repeated.
// Without tags the repository goes as a whole: then one that cannot go stays with all that leads to it, for another try, and
// the answer is a heldError.
func (o *ociRegistry) removeReferrers(ctx context.Context, repo, digest string, tags func() ([]registryTag, error)) error {
	var list ociManifest
	_, err := o.getJSONLimit(ctx, "/v2/"+repo+"/referrers/"+digest, "application/vnd.oci.image.index.v1+json", &list, 64<<20)
	if isOCIStatus(err, http.StatusNotFound) || err == nil && len(list.Manifests) == 0 {
		return nil
	}
	if err != nil {
		return err
	}
	var tagged []registryTag
	if tags != nil {
		if tagged, err = tags(); err != nil {
			return err
		}
	}
	var held error
	for _, r := range list.Manifests {
		if !registryDigestRe.MatchString(r.Digest) || slices.ContainsFunc(tagged, func(t registryTag) bool { return t.digest == r.Digest }) {
			continue
		}
		err := o.removeReferrers(ctx, repo, r.Digest, tags)
		if err == nil {
			var gone bool
			if gone, err = o.removeImage(ctx, repo, r.Digest); err == nil && !gone && tags == nil {
				err = errInsideIndex
			}
		}
		if tags == nil {
			err = orHeld(err)
		}
		if isHeld(err) {
			held = err
		} else if err != nil {
			return err
		}
	}
	return held
}

// heldError is why one image waits while the deletion of a project goes on with the others, for registryHeldLimit at most.
type heldError string

func (e heldError) Error() string { return string(e) }

func isHeld(err error) bool {
	var held heldError
	return errors.As(err, &held)
}

const errInsideIndex = heldError("a signature or another attachment is inside an index without a tag: the deletion goes on when the registry's clean-up has taken that index")

// orHeld tells a failure on one manifest from one of the registry. Zot answers 500, each time, for a manifest that it took
// and cannot read. Without a 500 it is the registry that is away or refuses the login, and no wait may end that.
func orHeld(err error) error {
	if isOCIStatus(err, http.StatusInternalServerError) {
		return heldError("the registry fails on a manifest, which is tried again for 8 days: " + err.Error())
	}
	return err
}

// Give both queues a share of the sweep. Older replicas only read the
// ordinary queue and cannot discard build candidates when they see a pin.
func (h *Handler) finishRegistryCleanups(ctx context.Context, es *externalservice.ExternalService) error {
	return errors.Join(h.sweepRegistryCleanups(ctx, es, h.registryCleanups()),
		h.sweepRegistryCleanups(ctx, es, h.functionBuildCleanups()), h.finishRegistryTeardowns(ctx, es))
}

// finishRegistryTeardowns goes on with what a deletion left that an older replica ended: that one does not know these rows.
func (h *Handler) finishRegistryTeardowns(ctx context.Context, es *externalservice.ExternalService) error {
	ctx, cancel := context.WithTimeout(ctx, registryDeleteTimeout/2)
	defer cancel()
	projects, err := h.registryTeardowns().Distinct(ctx, "projectId", pgdoc.M{"serviceId": es.ID})
	if err != nil {
		return err
	}
	var errs []error
	for _, id := range projects {
		deleting, err := h.deletionRuns(ctx, id)
		if err == nil && !deleting {
			var failed registryFailures
			err = failed.orElse(h.emptyQueues(ctx, es, pgdoc.M{"projectId": id, "serviceId": es.ID}, []*pgdoc.Store{h.registryTeardowns()}, false, &failed))
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (h *Handler) sweepRegistryCleanups(ctx context.Context, es *externalservice.ExternalService, queue *pgdoc.Store) error {
	ctx, cancel := context.WithTimeout(ctx, registryDeleteTimeout/2)
	defer cancel()
	var left []registryCleanup
	if err := queue.Find(ctx, pgdoc.M{"serviceId": es.ID}, &left, pgdoc.Limit(registryCleanupBatch),
		pgdoc.Sort(pgdoc.SortKey{Field: "lastChecked", Kind: pgdoc.KNum, NullsFirst: true}, pgdoc.Asc("_id"))); err != nil {
		return err
	}
	var errs []error
	for i := range left {
		if ctx.Err() != nil {
			break
		}
		// Rotate even on a timeout or a busy project lock. This must commit
		// before any network work and survive API restarts.
		found, err := queue.SetByID(ctx, left[i].ID, pgdoc.M{"lastChecked": time.Now().UnixMilli()}, nil)
		if err != nil {
			return errors.Join(append(errs, err)...)
		}
		if !found {
			continue
		}
		reg, cfg, err := h.registryClient(es, registryAccess(left[i].Repository, "pull", "delete"))
		if err != nil {
			return errors.Join(append(errs, err)...)
		}
		item, stop := context.WithTimeout(ctx, registryCleanupTimeout)
		err = h.withRegistryLock(item, left[i].ProjectID, func() error {
			if deleting, err := h.deletionRuns(item, left[i].ProjectID); err != nil || deleting {
				return err
			}
			var c registryCleanup // the delete that wrote it may have ended meanwhile
			found, err := queue.Get(item, left[i].ID, &c)
			if err != nil || !found {
				return err
			}
			if queue.Name() == registry.FunctionBuildCleanups {
				return h.cleanFunctionBuildImage(item, reg, es, cfg.Host, &c)
			}
			_, err = h.cleanRegistryImage(item, reg, cfg.Host, &c)
			return err
		})
		stop()
		if err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// notePushRight is called before anybody gets the right to push into the project's repositories, the portal's own writes
// included: it records until when such a push can still end, which a deletion waits for. The project is read again under
// its row lock: a deletion that began gets no new right, and one that begins later finds the record.
func (h *Handler) notePushRight(ctx context.Context, p *Project) error {
	ends := time.Now().UTC().Add(registryDrain)
	noted := func(p *Project) bool { return p.RegistryPushesUntil != nil && !p.RegistryPushesUntil.Before(ends) }
	if noted(p) {
		return nil
	}
	projects := h.svc.repo.col
	return projects.DB().WithTx(ctx, func(ctx context.Context) error {
		stored, err := h.svc.repo.findForUpdate(ctx, p.ID)
		if err != nil {
			return err
		}
		if stored == nil || stored.Status == StatusDeleteInProgress || stored.Status == StatusDeleted {
			return ErrProjectDeleting
		}
		if noted(stored) {
			return nil
		}
		_, err = projects.SetByID(ctx, p.ID, pgdoc.M{"registryPushesUntil": ends.Add(registryPushNote)}, nil)
		return err
	})
}

// noteOldPushes is for a project without a record, before its teardown takes anything away: an older version may have given
// a right to push just before the deletion, unless the project never had a login that can push, a build, a mirror or a
// repository. A registry that does not answer leaves that open, so the deletion waits.
func (h *Handler) noteOldPushes(ctx context.Context, p *Project) error {
	if p.RegistryPushesUntil != nil || p.BillingStoppedAt == nil {
		return nil
	}
	ends := p.BillingStoppedAt.Add(registryDrain)
	if !time.Now().Before(ends) {
		return nil
	}
	used, err := h.registryUsed(ctx, p)
	if err != nil || !used {
		return err
	}
	p.RegistryPushesUntil = &ends
	_, err = h.svc.repo.col.SetByID(ctx, p.ID, pgdoc.M{"registryPushesUntil": ends}, nil)
	return err
}

func (h *Handler) registryUsed(ctx context.Context, p *Project) (bool, error) {
	var registries []*externalservice.ExternalService
	for _, id := range p.ServiceIDs() {
		es, err := h.esSvc.Get(ctx, id)
		if errors.Is(err, externalservice.ErrNotFound) {
			continue
		}
		if err != nil {
			return false, err
		}
		if _, gone := es.DataGoneSince(); es.IsRegistry() && !gone {
			registries = append(registries, es)
		}
	}
	if len(registries) == 0 {
		return false, nil
	}
	db := h.cloud.DB()
	for _, trace := range []struct {
		table string
		where pgdoc.M
	}{
		{"registry_tokens", pgdoc.M{"$or": []pgdoc.M{{"push": true}, {"kind": "revoked"}}}}, // a revoked one leaves no more than its kind
		{"function_builds", pgdoc.M{}},
		{"sandbox_templates", pgdoc.M{"$or": []pgdoc.M{{"managedImport": true}, {"managedBuild": true}}}},
		{"registry_mirrors", pgdoc.M{}},
	} {
		trace.where["projectId"] = p.ID
		if used, err := db.C(trace.table).Exists(ctx, trace.where); err != nil || used {
			return used, err
		}
	}
	for _, es := range registries {
		if row, err := h.cloud.FindByServiceIDAndExternalID(ctx, es.ID, p.ID); err != nil || row != nil {
			return row != nil, err
		}
		if repos, err := h.projectRepositories(ctx, es, p.ID); err != nil || len(repos) > 0 {
			return true, nil
		}
	}
	return false, nil
}

// errRegistryDraining keeps a project in deletion until no push from before can end any more.
var errRegistryDraining = errors.New("a push from before the deletion may still end: its images are looked for once more")

// teardownRegistry ends what a project that is being deleted has in the container registries: the tokens first, then every
// image, then the rows that bill them. It can be repeated. No login of the project gets a pass any more, and none can be
// made (newRegistryToken), but one from before may still push: the project is forgotten only after a sweep that began when
// the last such pass was over, as nothing would ever look for a tag that came later.
func (h *Handler) teardownRegistry(ctx context.Context, p *Project, rows []cloud.CloudResource) error {
	draining := p.RegistryPushesUntil != nil && time.Now().Before(*p.RegistryPushesUntil)
	if _, err := h.cloud.DB().C(registryAttachmentsCollection).DeleteMany(ctx, pgdoc.M{"projectId": p.ID}); err != nil {
		return fmt.Errorf("registry attachments: %w", err)
	}
	if h.regTokens != nil {
		// The project delete transaction removes service account credentials together.
		if _, err := h.regTokens.DeleteMany(ctx, pgdoc.M{"projectId": p.ID, "kind": pgdoc.M{"$ne": registry.KindServiceAccount}}); err != nil {
			return fmt.Errorf("tokens: %w", err)
		}
	}
	queues := []*pgdoc.Store{h.registryTeardowns(), h.functionBuildCleanups()}
	attached := false
	var errs []error
	for _, id := range p.ServiceIDs() {
		es, err := h.esSvc.Get(ctx, id)
		if errors.Is(err, externalservice.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if !es.IsRegistry() {
			continue
		}
		if !attached { // whoever began before the deletion ends first; the next ones see its status (deletionRuns)
			if err := h.withRegistryLock(ctx, p.ID, func() error { return nil }); err != nil {
				return err
			}
		}
		attached = true
		err = h.emptyRegistry(ctx, es, p, queues, draining)
		h.noteNotDeleted(ctx, p, es.ID, err)
		errs = append(errs, err)
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	if attached && draining {
		return errRegistryDraining
	}
	for _, queue := range append(queues, h.registryCleanups()) {
		if _, err := queue.DeleteMany(ctx, pgdoc.M{"projectId": p.ID}); err != nil {
			return err
		}
	}
	now := time.Now().UTC()
	for i := range rows {
		if err := h.cloud.DeleteAndArchive(ctx, &rows[i], now); err != nil {
			return err
		}
	}
	return nil
}

// registryFailures are those of one sweep that did not stop it: one image or repository must not keep the others.
type registryFailures struct {
	mu   sync.Mutex
	errs []error
}

// add answers the first failure once there are so many that the registry itself is at fault, and the sweep stops.
func (f *registryFailures) add(err error) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.errs = append(f.errs, err)
	if len(f.errs) < registryFailuresMax {
		return nil
	}
	return f.errs[0]
}

// orElse is what the sweep failed on, else err.
func (f *registryFailures) orElse(err error) error {
	return cmp.Or(errors.Join(f.errs...), err)
}

// emptyRegistry deletes every image of the project in one registry, one repository after the other: first its images with a
// tag, then what is left of those that have none any more. A large registry takes several sweeps, and none begins again:
// what is left of a repository is known from its tags and from queues, and Project.RegistryEmptied names the last one that
// was done. The registry goes on listing a repository that is empty, so without that each sweep would ask for all of them.
func (h *Handler) emptyRegistry(ctx context.Context, es *externalservice.ExternalService, p *Project, queues []*pgdoc.Store, draining bool) error {
	repos, err := h.projectRepositories(ctx, es, p.ID)
	if err != nil {
		return err
	}
	// The rows of tag deletes from before: the cleanup job forgets one whose image is a part of another.
	takeRows := func() error {
		return h.queueTeardown(ctx, "registry_cleanups", `doc->>'projectId' = $2`, `doc->'digests'`, p.ID, es.ID, p.ID)
	}
	if err := takeRows(); err != nil {
		return err
	}
	// A tag that the registry failed on is tried again, also in a repository that is done.
	again, err := h.registryTeardowns().Distinct(ctx, "repository", pgdoc.M{"projectId": p.ID, "serviceId": es.ID, "tag": pgdoc.M{"$exists": true}})
	if err != nil {
		return err
	}
	slices.Sort(repos)
	var failed registryFailures
	for _, repo := range repos {
		done := repo <= p.RegistryEmptied[es.ID]
		if done && !slices.Contains(again, repo) {
			continue
		}
		if err := h.emptyRepository(ctx, es, p.ID, repo, &failed); err != nil {
			return err
		}
		if err := h.emptyQueues(ctx, es, pgdoc.M{"projectId": p.ID, "serviceId": es.ID, "repository": repo}, queues, draining, &failed); err != nil && !isHeld(err) {
			return err
		}
		// draining: a push from before can still come, and a sweep after that looks into every repository again.
		if done || draining || len(failed.errs) > 0 {
			continue
		}
		emptied := maps.Clone(p.RegistryEmptied)
		if emptied == nil {
			emptied = map[string]string{}
		}
		emptied[es.ID] = repo
		if _, err := h.cloud.DB().C("project").SetByID(ctx, p.ID, pgdoc.M{"registryEmptied": emptied}, nil); err != nil {
			return err
		}
		p.RegistryEmptied = emptied
	}
	// Rows of repositories that the registry does not list, or that have some left after their turn.
	if err := takeRows(); err != nil {
		return err
	}
	return failed.orElse(h.emptyQueues(ctx, es, pgdoc.M{"projectId": p.ID, "serviceId": es.ID}, queues, draining, &failed))
}

// queueTeardown moves what table knows of images into registryTeardowns: the rows of a provider that match where ($1 is the
// provider, $2 is arg). Both tables name an image <provider>/<repository>@<digest>.
func (h *Handler) queueTeardown(ctx context.Context, table, where, digests, projectID, serviceID, arg string) error {
	for _, s := range []*pgdoc.Store{h.cloud.DB().C(table), h.registryTeardowns()} {
		if err := s.Ensure(ctx); err != nil {
			return err
		}
	}
	_, err := h.cloud.DB().Pool.Exec(ctx, `WITH moved AS (DELETE FROM `+table+` WHERE doc->>'serviceId' = $1 AND `+where+` RETURNING id, doc)
		INSERT INTO `+registry.TeardownCleanups+` AS t (id, doc)
		SELECT id, jsonb_build_object('projectId',$3::text,'serviceId',$1::text,'repository',doc->'repository',
			'digests',`+digests+`,'createdAt',now()) FROM moved `+keepMoreDigests, serviceID, arg, projectID)
	return err
}

// putTeardown writes a row, unless there is one that names as much.
func (h *Handler) putTeardown(ctx context.Context, c registryCleanup) error {
	c.CreatedAt = time.Now().UTC()
	row, _, err := pgdoc.Marshal(c)
	if err != nil {
		return err
	}
	_, err = h.cloud.DB().Pool.Exec(ctx, `INSERT INTO `+registry.TeardownCleanups+` AS t (id, doc) VALUES ($1, $2) `+keepMoreDigests, c.ID, row)
	return err
}

// An image that another tag's worker is deleting reads with parts missing: the row that names more of them stays.
const keepMoreDigests = `ON CONFLICT (id) DO UPDATE SET doc = excluded.doc
	WHERE jsonb_array_length(excluded.doc->'digests') > jsonb_array_length(t.doc->'digests')`

// emptyQueues deletes what the registryCleanups that match filter name, with what is attached to it, and forgets them. An
// image inside another one goes after that one, which can be anywhere in the list: rounds over what is left go on while
// they help. A row stays, with a heldError, while something with a subject is left, which the registry keeps for ever, or a
// manifest that the registry fails on. One that waited too long goes at its first try: a sweep can end before the last round.
func (h *Handler) emptyQueues(ctx context.Context, es *externalservice.ExternalService, filter pgdoc.M, queues []*pgdoc.Store, draining bool, failed *registryFailures) error {
	var held error
	for _, queue := range queues {
		var left []registryCleanup
		if err := queue.Find(ctx, filter, &left); err != nil {
			return err
		}
		for before := math.MaxInt; len(left) > 0; {
			last := len(left) >= before
			before = len(left)
			var mu sync.Mutex
			var inside []registryCleanup
			var why error
			g, gctx := errgroup.WithContext(ctx)
			g.SetLimit(registryAtOnce)
			for _, c := range left {
				if gctx.Err() != nil {
					break
				}
				g.Go(func() error {
					err := h.emptyRow(gctx, es, queue, &c, last, draining)
					if isHeld(err) {
						mu.Lock()
						defer mu.Unlock()
						inside = append(inside, c)
						why = fmt.Errorf("%s: %w", strings.TrimPrefix(c.ID, es.ID+"/"), err)
						return nil
					}
					if err != nil {
						return failed.add(err)
					}
					return nil
				})
			}
			if err := cmp.Or(g.Wait(), ctx.Err()); err != nil {
				return err
			}
			if last && why != nil {
				held = why
			}
			if last {
				break
			}
			left = inside
		}
	}
	return held
}

// emptyRow is emptyQueues for one row. last: no other row is left that could free an image inside another one, so one
// without a subject is left to the registry's clean-up. So is that of an overdue row: the row of an index names all that is
// inside it (readParts), so what this row leaves there goes with that one.
func (h *Handler) emptyRow(ctx context.Context, es *externalservice.ExternalService, queue *pgdoc.Store, c *registryCleanup, last, draining bool) error {
	reg, cfg, err := h.registryClient(es, registryAccess(c.Repository, "pull", "delete"))
	if err != nil {
		return err
	}
	if queue.Name() == registry.FunctionBuildCleanups && c.functionBuildScope(es, cfg.Host) == "" {
		return nil // not a candidate for this registry
	}
	overdue := time.Since(c.CreatedAt) > registryHeldLimit
	last = last || overdue
	var held error
	wait := func(err error) error {
		if err = orHeld(err); isHeld(err) {
			held, err = err, nil
		}
		return err
	}
	if c.Tag != "" { // emptyRepository has tried to delete it
		_, err := reg.head(ctx, http.MethodHead, "/v2/"+c.Repository+"/manifests/"+c.Tag)
		if err == nil {
			err = heldError("the registry failed on this tag: the next sweep tries it again")
		}
		if err := wait(err); err != nil && !isOCIStatus(err, http.StatusNotFound) {
			return err
		}
	}
	var unread map[string]error
	if queue.Name() == registry.TeardownCleanups {
		if unread, err = h.readParts(ctx, reg, queue, c); err != nil {
			return err
		}
	}
	for _, digest := range c.Digests {
		err := unread[digest]
		if err == nil || overdue {
			var gone bool
			gone, err = reg.removeImage(ctx, c.Repository, digest)
			if (err != nil || !gone && last) && reg.reclaims(ctx, c.Repository, digest) {
				slog.Warn("teardown: an image without a tag is left to the registry's clean-up", "repository", c.Repository, "digest", digest, "err", err)
				gone, err = true, nil
			}
			if err == nil && !gone {
				err = errInsideIndex
			}
		}
		if err := wait(err); err != nil {
			return err // the row stays: nothing else knows of it
		}
		if err := wait(reg.removeReferrers(ctx, c.Repository, digest, nil)); err != nil {
			return err
		}
	}
	if held != nil && overdue {
		slog.Warn("teardown: something that the registry does not delete stays in it", "image", c.ID, "err", held)
		held = nil
	}
	if held != nil || draining { // a push from before can still attach something to it
		return held
	}
	_, err = queue.DeleteByID(ctx, c.ID)
	return err
}

// readParts adds to a row what is inside its images, before the first of them goes: nothing names a part after that, and one
// that is signed stays for ever. A pull names an index alone, and a part that the registry failed on hid its own parts.
// unread holds the images that the registry fails on.
func (h *Handler) readParts(ctx context.Context, reg *ociRegistry, queue *pgdoc.Store, c *registryCleanup) (unread map[string]error, err error) {
	unread = map[string]error{}
	digests := slices.Clone(c.Digests)
	for i := 0; i < len(digests); i++ {
		im, err := h.registryImage(ctx, reg, c.Repository, digests[i])
		switch {
		case len(im.digests) > 0, isOCIStatus(err, http.StatusNotFound):
		case isHeld(orHeld(err)):
			unread[digests[i]] = err
		default:
			return nil, err
		}
		for _, part := range im.digests {
			if len(digests) <= registryMaxParts && !slices.Contains(digests, part) {
				digests = append(digests, part)
			}
		}
	}
	if len(digests) > len(c.Digests) {
		if _, err := queue.SetByID(ctx, c.ID, pgdoc.M{"digests": digests}, nil); err != nil {
			return nil, err
		}
		c.Digests = digests
	}
	return unread, nil
}

// reclaims reports that an image without a tag needs no delete: it is gone, or the registry's own clean-up takes it. Zot
// keeps one that names a subject for ever.
func (o *ociRegistry) reclaims(ctx context.Context, repo, digest string) bool {
	var m struct {
		Subject *ociDescriptor `json:"subject"`
	}
	_, err := o.getJSON(ctx, "/v2/"+repo+"/manifests/"+digest, manifestAccept, &m)
	return isOCIStatus(err, http.StatusNotFound) || err == nil && m.Subject == nil
}

// emptyRepository deletes the images that have a tag, each with what is inside it: else their space comes back days later.
// Each gets its registryCleanup before its tag goes, as nothing in the registry names it then. What is attached to an image
// is not looked for here: to answer that, the registry reads every manifest that the repository still has, so emptyQueues
// asks when the tagged ones are gone. The images that lost their tag to a later push are known from their pulls; to sign
// one is to read it, which counts as a pull. A tag that the registry fails on gets a row that says since when.
func (h *Handler) emptyRepository(ctx context.Context, es *externalservice.ExternalService, projectID, repo string, failed *registryFailures) error {
	reg, _, err := h.registryClient(es, registryAccess(repo, "pull", "delete"))
	if err != nil {
		return err
	}
	names, err := reg.tagNames(ctx, repo)
	if isOCIStatus(err, http.StatusNotFound) {
		return nil
	}
	if err != nil {
		return failed.add(err)
	}
	if err := h.queueTeardown(ctx, "registry_pulls", `doc->>'repository' = $2`, `jsonb_build_array(doc->'digest')`, projectID, es.ID, repo); err != nil {
		return err
	}
	var gone atomic.Int64
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(registryAtOnce)
	for _, tag := range names {
		if gctx.Err() != nil {
			break
		}
		g.Go(func() error {
			err := h.removeTagged(gctx, reg, es.ID, projectID, repo, tag)
			if err == nil {
				gone.Add(1)
				return nil
			}
			if isOCIStatus(err, http.StatusInternalServerError) {
				slog.Warn("teardown: the registry fails on a tag", "repository", repo, "tag", tag, "err", err)
				err = h.putTeardown(gctx, registryCleanup{ID: es.ID + "/" + repo + ":" + tag, ProjectID: projectID, ServiceID: es.ID, Repository: repo, Digests: []string{}, Tag: tag})
			}
			if err != nil {
				return failed.add(err)
			}
			return nil
		})
	}
	if err := cmp.Or(g.Wait(), ctx.Err()); err != nil {
		return fmt.Errorf("%d of %d tags of %s are deleted, the next sweep goes on with the others: %w", gone.Load(), len(names), repo, err)
	}
	return nil
}

// removeTagged deletes the image that a tag names, with all its tags and what is inside it, in a repository that goes as a
// whole. An image inside another one loses this tag alone: it goes with the other one.
func (h *Handler) removeTagged(ctx context.Context, reg *ociRegistry, serviceID, projectID, repo, tag string) error {
	hdr, err := reg.head(ctx, http.MethodHead, "/v2/"+repo+"/manifests/"+tag)
	if isOCIStatus(err, http.StatusNotFound) {
		return nil // another tag named the same image
	}
	if err != nil {
		return err
	}
	digest := hdr.Get("Docker-Content-Digest")
	if !registryDigestRe.MatchString(digest) {
		return fmt.Errorf("registry: no digest for %s:%s", repo, tag)
	}
	digests, whole := []string{digest}, true
	switch mediaType, _, _ := strings.Cut(hdr.Get("Content-Type"), ";"); mediaType {
	case "application/vnd.oci.image.manifest.v1+json", "application/vnd.docker.distribution.manifest.v2+json": // one image
	default:
		// 404: another tag named the same image, and its row is written. A part that cannot be read waits in the row of this
		// image. Any other failure is tried again with the image still there, as nothing else names its parts.
		im, err := h.registryImage(ctx, reg, repo, digest)
		whole = err == nil
		if len(im.digests) > 0 {
			digests = im.digests
		} else if err != nil && !isOCIStatus(err, http.StatusNotFound) {
			return err
		}
	}
	if err := h.putTeardown(ctx, registryCleanup{ID: serviceID + "/" + repo + "@" + digest, ProjectID: projectID, ServiceID: serviceID, Repository: repo, Digests: digests}); err != nil {
		return err
	}
	if gone, err := reg.removeImage(ctx, repo, digest); !gone {
		if err := reg.remove(ctx, repo, tag); err != nil {
			return err
		}
		if err != nil {
			slog.Warn("teardown: an image is left to the registry's clean-up", "repository", repo, "digest", digest, "err", err)
		}
		return nil
	}
	for _, part := range digests[1:] {
		if !whole {
			break // emptyRow reads the parts once more before one of them goes
		}
		_, _ = reg.removeImage(ctx, repo, part) // the row names it: emptyRow tries again and says why it stays
	}
	return nil
}
