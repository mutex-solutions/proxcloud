package project

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/paging"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

const lifecycleHistory = 30 * 24 * time.Hour

type lifecycleSettings struct {
	ProjectID string            `json:"projectId"`
	ServiceID string            `json:"serviceId"`
	Document  registryLifecycle `json:"document"`
	Revision  int64             `json:"revision"`
	NextRunAt *time.Time        `json:"nextRunAt,omitempty"`
	RunID     string            `json:"runId,omitempty"` // unfinished list, still due
}

func (s lifecycleSettings) key() string { return s.ServiceID + "/" + s.ProjectID }

type lifecycleRequest struct {
	Document *registryLifecycle `json:"document"`
	Revision *int64             `json:"revision"`
}

func (h *Handler) lifecycleRequest(w http.ResponseWriter, r *http.Request, projectID, serviceID string) (lifecycleRequest, bool) {
	var in lifecycleRequest
	err := json.UnmarshalRead(http.MaxBytesReader(w, r.Body, 256<<10), &in, json.RejectUnknownMembers(true))
	switch {
	case err != nil || in.Document == nil:
		h.fail(w, httpx.BadRequest("Supply a life cycle document with valid rule names and integer limits"))
	case r.Method == http.MethodPut && (in.Revision == nil || *in.Revision < 0):
		h.fail(w, httpx.BadRequest("Supply the current revision, or 0 for the first change"))
	default:
		if err := in.Document.validate(projectID); err != nil {
			h.fail(w, httpx.BadRequest(err.Error()))
			return in, false
		}
		if len(in.Document.Mirrors) > 0 {
			rows, err := projectMirrors(r.Context(), h.cloud.DB(), serviceID, projectID)
			if err != nil {
				h.fail(w, err)
				return in, false
			}
			for id := range in.Document.Mirrors {
				known := false
				for _, m := range rows {
					if m.Host == id {
						known = true
						break
					}
				}
				if !known {
					h.fail(w, httpx.BadRequest("Unknown mirror ID: "+id))
					return in, false
				}
			}
		}
		return in, true
	}
	return in, false
}

func lifecycleClock(ctx context.Context, db *pgdoc.DB) (time.Time, error) {
	var now time.Time
	const q = "SELECT clock_timestamp()"
	var err error
	if tx, e := db.Tx(ctx); e == nil {
		err = tx.QueryRow(ctx, q).Scan(&now)
	} else {
		err = db.Pool.QueryRow(ctx, q).Scan(&now)
	}
	return now.UTC(), err
}

func lifecycleRunFilter(projectID, serviceID string, now time.Time) pgdoc.M {
	return pgdoc.M{"projectId": projectID, "serviceId": serviceID, "startedAt": pgdoc.M{"$gte": now.Add(-lifecycleHistory)}}
}

func (h *Handler) registryLifecycleGet(w http.ResponseWriter, r *http.Request) {
	_, p, es, ok := h.projectRegistry(w, r, rbac.ProjectCloudResourceRead)
	if !ok {
		return
	}
	ctx, db := r.Context(), h.cloud.DB()
	out := struct {
		lifecycleSettings
		HistorySince *time.Time    `json:"historySince,omitempty"`
		LastRun      *lifecycleRun `json:"lastRun,omitempty"`
	}{lifecycleSettings: lifecycleSettings{ProjectID: p.ID, ServiceID: es.ID}}
	if _, err := db.C("registry_lifecycle").Get(ctx, out.key(), &out.lifecycleSettings); err != nil {
		h.fail(w, err)
		return
	}
	now, err := lifecycleClock(ctx, db)
	if err != nil {
		h.fail(w, err)
		return
	}
	c, err := lifecycleCursor(ctx, db, es.ID, now)
	if err != nil {
		h.fail(w, err)
		return
	}
	if c.Seen != "" {
		out.HistorySince = &c.PullsSince
	}
	var last lifecycleRun
	found, err := db.C("registry_lifecycle_runs").FindOne(ctx, lifecycleRunFilter(p.ID, es.ID, now), &last, pgdoc.Sort(pgdoc.DescK("startedAt", pgdoc.KTime)))
	if err != nil {
		h.fail(w, err)
		return
	}
	if found {
		out.LastRun = &last
	}
	httpx.OK(w, out)
}

func (h *Handler) registryLifecyclePut(w http.ResponseWriter, r *http.Request) {
	u, p, es, ok := h.projectRegistry(w, r, rbac.ProjectCloudResourceManage)
	if !ok {
		return
	}
	in, ok := h.lifecycleRequest(w, r, p.ID, es.ID)
	if !ok {
		return
	}
	ctx, db := r.Context(), h.cloud.DB()
	// The first write, including its audit, must also be atomic on an empty site.
	for _, table := range []string{"registry_lifecycle", "registry_lifecycle_runs", "registry_lifecycle_batches", "auditEvent"} {
		if err := db.C(table).Ensure(ctx); err != nil {
			h.fail(w, err)
			return
		}
	}
	var settings lifecycleSettings
	err := db.WithTx(ctx, func(ctx context.Context) error {
		// Queue behind at most the current batch. This also serializes two first writes.
		if err := db.LockXact(ctx, "registry:"+p.ID); err != nil {
			return err
		}
		var current Project
		found, err := db.C("project").GetForUpdate(ctx, p.ID, &current)
		if err != nil {
			return err
		}
		if !found || !current.HasService(es.ID) || current.Status == StatusDeleted || current.Status == StatusDeleteInProgress {
			return errNoRegistry
		}
		store := db.C("registry_lifecycle")
		settings = lifecycleSettings{ProjectID: p.ID, ServiceID: es.ID}
		if _, err := store.Get(ctx, settings.key(), &settings); err != nil {
			return err
		}
		if settings.Revision != *in.Revision {
			return conflict("The life cycle rules changed. Reload them before saving")
		}
		now, err := lifecycleClock(ctx, db)
		if err != nil {
			return err
		}
		settings.Document = *in.Document
		if err := h.saveLifecycle(ctx, p, &settings, now); err != nil {
			return err
		}
		ev := registryAudit(u, p, audit.ActionUpdate)
		ev.ResourceMetadata = map[string]any{"field": "registryLifecycle", "serviceId": es.ID, "previousRevision": *in.Revision, "revision": settings.Revision}
		return h.audit.Log(ctx, ev)
	})
	if err != nil {
		h.fail(w, err)
		return
	}
	httpx.OK(w, settings)
}

// Call under the project's registry lock, in the same transaction as the
// mirror change. A saved deletion list must not outlive a policy change.
func (h *Handler) saveLifecycle(ctx context.Context, p *Project, settings *lifecycleSettings, now time.Time) error {
	db := h.cloud.DB()
	if settings.RunID != "" {
		var run lifecycleRun
		if found, err := db.C("registry_lifecycle_runs").Get(ctx, settings.RunID, &run); err != nil {
			return err
		} else if !found {
			return errors.New("missing registry life cycle run")
		}
		if err := h.finishLifecycleRun(ctx, p, &run, "cancelled", now); err != nil {
			return err
		}
	}
	settings.RunID, settings.NextRunAt = "", nil
	settings.Revision++
	if len(settings.Document.Policies) != 0 || len(settings.Document.Mirrors) != 0 {
		settings.NextRunAt = new(now.Add(time.Hour))
	}
	return db.C("registry_lifecycle").Upsert(ctx, settings.key(), settings)
}

func (h *Handler) registryLifecyclePreview(w http.ResponseWriter, r *http.Request) {
	_, p, es, ok := h.projectRegistry(w, r, rbac.ProjectCloudResourceRead)
	if !ok {
		return
	}
	in, ok := h.lifecycleRequest(w, r, p.ID, es.ID)
	if !ok {
		return
	}
	page, ok := paging.FromRequest(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), registryReadTimeout)
	defer cancel()
	plan, _, err := h.planLifecycle(ctx, p, es, *in.Document, &page)
	if err != nil {
		h.fail(w, err)
		return
	}
	lines, err := h.lifecyclePreviewPage(ctx, es, p.ID, plan, page)
	if err != nil {
		h.fail(w, err)
		return
	}
	httpx.Page(w, map[string]any{"lines": lines, "kept": plan.kept, "held": plan.held}, paging.OffsetPaging(page, int64(len(plan.remove))))
}

// A push can move a tag between activity polls. Do not attach the old dates
// to a new digest or silently drop rows and leave misleading page totals.
// Check only this page with portal HEADs: no upstream fetch or pull notes.
func (h *Handler) lifecyclePreviewPage(ctx context.Context, es *externalservice.ExternalService, project string, plan lifecyclePlan, page paging.Params) ([]lifecycleLine, error) {
	visible := plan.page(page)
	lines := make([]lifecycleLine, 0, len(visible))
	for len(visible) != 0 {
		// decide groups candidates by repository. Reuse one read-only pass
		// per group and the registry client's bounded HEAD concurrency.
		repo := visible[0].repository
		var tags []string
		for _, candidate := range visible {
			if candidate.repository != repo {
				break
			}
			tags = append(tags, candidate.name)
		}
		reg, _, err := h.registryClient(es, registryAccess(repo, "pull"))
		if err != nil {
			return nil, err
		}
		digests, err := reg.manifestDigests(ctx, repo, tags)
		if err != nil {
			return nil, registryDown(err)
		}
		for i, digest := range digests {
			if digest != visible[i].digest { // also empty on a missing tag
				return nil, conflict("A tag in this preview changed or disappeared. Wait for the registry activity update, then preview again")
			}
			lines = append(lines, lifecycleLineOf(project, visible[i]))
		}
		visible = visible[len(tags):]
	}
	return lines, nil
}

func (h *Handler) registryLifecycleRuns(w http.ResponseWriter, r *http.Request) {
	_, p, es, ok := h.projectRegistry(w, r, rbac.ProjectCloudResourceRead)
	if !ok {
		return
	}
	page, ok := paging.FromRequest(w, r)
	if !ok {
		return
	}
	ctx, db := r.Context(), h.cloud.DB()
	now, err := lifecycleClock(ctx, db)
	if err != nil {
		h.fail(w, err)
		return
	}
	filter := lifecycleRunFilter(p.ID, es.ID, now)
	store := db.C("registry_lifecycle_runs")
	id := chi.URLParam(r, "run")
	if id == "" {
		runs, total, err := paging.Offset[lifecycleRun](ctx, store, filter, []pgdoc.SortKey{pgdoc.DescK("startedAt", pgdoc.KTime)}, page)
		if err != nil {
			h.fail(w, err)
			return
		}
		httpx.Page(w, runs, paging.OffsetPaging(page, total))
		return
	}
	filter["_id"] = id
	var run lifecycleRun
	found, err := store.FindOne(ctx, filter, &run)
	if err != nil {
		h.fail(w, err)
		return
	}
	if !found {
		h.fail(w, httpx.NotFound("Life cycle run not found"))
		return
	}
	lines := make([]lifecycleLine, 0, page.Limit)
	for i := int(min(page.Offset, int64(run.Total))); i < run.Total && len(lines) < page.Limit; {
		batch, err := run.batch(ctx, db, i)
		if err != nil {
			h.fail(w, err)
			return
		}
		rest := batch.Lines[i%lifecycleBatchSize:]
		n := min(len(rest), page.Limit-len(lines))
		lines = append(lines, rest[:n]...)
		i += n
	}
	if run.Status == "cancelled" {
		for i := range lines {
			if lines[i].Status == "" {
				lines[i].Status = "cancelled"
			}
		}
	}
	httpx.Page(w, map[string]any{"run": run, "lines": lines}, paging.OffsetPaging(page, int64(run.Total)))
}
