package project

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/registry"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

const lifecycleBatchSize = 50
const lifecycleInterval = 24 * time.Hour

type lifecycleRun struct {
	ID           string     `json:"id"`
	ProjectID    string     `json:"projectId"`
	ServiceID    string     `json:"serviceId"`
	Revision     int64      `json:"revision"`
	StartedAt    time.Time  `json:"startedAt"`
	HistorySince time.Time  `json:"historySince"`
	FinishedAt   *time.Time `json:"finishedAt,omitempty"`
	Status       string     `json:"status"`
	Total        int        `json:"total"`
	Deleted      int        `json:"deleted"`
	Gone         int        `json:"gone"`
	Kept         int        `json:"kept"`
	Unknown      int        `json:"unknown"`
}

func (r lifecycleRun) done() int { return r.Deleted + r.Gone + r.Kept + r.Unknown }

type lifecycleLine struct {
	Repository   string     `json:"repository"`
	Tag          string     `json:"tag"`
	Digest       string     `json:"digest"`
	PushedAt     time.Time  `json:"pushedAt"`
	FirstSeen    bool       `json:"firstSeen,omitempty"`
	LastPulledAt *time.Time `json:"lastPulledAt,omitempty"`
	Policy       int        `json:"policy"`
	MirrorID     string     `json:"mirrorId,omitempty"`
	Rule         int        `json:"rule"`
	Subject      string     `json:"subject,omitempty"`
	Status       string     `json:"status,omitempty"`
}

func lifecycleLineOf(project string, l lifecycleRemoval) lifecycleLine {
	line := lifecycleLine{Repository: strings.TrimPrefix(l.repository, project+"/"), Tag: l.name, Digest: l.digest,
		PushedAt: l.date(), FirstSeen: l.pushedAt.IsZero(), Policy: l.policy, MirrorID: l.mirrorID, Rule: l.rule, Subject: l.subject}
	if !l.lastPulledAt.IsZero() {
		line.LastPulledAt = &l.lastPulledAt
	}
	return line
}

// Each checkpoint rewrites at most 50 lines, not the whole project's list.
type lifecycleBatch struct {
	ID        string          `json:"id"`
	ProjectID string          `json:"projectId"`
	RunID     string          `json:"runId"`
	Lines     []lifecycleLine `json:"lines"`
}

func (r lifecycleRun) batchID(i int) string { return fmt.Sprintf("%s/%d", r.ID, i/lifecycleBatchSize) }

func (r lifecycleRun) batch(ctx context.Context, db *pgdoc.DB, i int) (lifecycleBatch, error) {
	var b lifecycleBatch
	found, err := db.C("registry_lifecycle_batches").Get(ctx, r.batchID(i), &b)
	if err == nil && (!found || b.RunID != r.ID || b.ProjectID != r.ProjectID || len(b.Lines) != min(lifecycleBatchSize, r.Total-i+i%lifecycleBatchSize)) {
		err = errors.New("missing or incomplete registry life cycle batch")
	}
	return b, err
}

// RunRegistryLifecycle visits each due registry in turn, one batch at a time.
// A failure leaves the unattempted lines due for the next ten-minute tick.
func (h *Handler) RunRegistryLifecycle(ctx context.Context) {
	db := h.cloud.DB()
	now, err := lifecycleClock(ctx, db)
	var due []lifecycleSettings
	if err == nil {
		err = db.C("registry_lifecycle").Find(ctx, pgdoc.M{"nextRunAt": pgdoc.M{"$lte": now}}, &due, pgdoc.Sort(pgdoc.AscK("nextRunAt", pgdoc.KTime)))
	}
	if err != nil {
		slog.Error("registry life cycle: list due projects", "err", err)
		return
	}
	var old []struct{ ID string }
	runs := db.C("registry_lifecycle_runs")
	if err = runs.Find(ctx, pgdoc.M{"startedAt": pgdoc.M{"$lt": now.Add(-lifecycleHistory)}, "status": pgdoc.M{"$ne": "running"}}, &old); err == nil && len(old) != 0 {
		var ids []string
		for _, r := range old {
			ids = append(ids, r.ID)
		}
		if _, err = db.C("registry_lifecycle_batches").DeleteMany(ctx, pgdoc.M{"runId": pgdoc.M{"$in": ids}}); err == nil {
			_, err = runs.DeleteMany(ctx, pgdoc.M{"_id": pgdoc.M{"$in": ids}})
		}
	}
	if err != nil {
		slog.Warn("registry life cycle: expire runs", "err", err)
	}
	for len(due) > 0 && ctx.Err() == nil {
		settings := due[0]
		due = due[1:]
		more, err := h.lifecycleStep(ctx, &settings)
		if err != nil {
			slog.Warn("registry life cycle: paused", "projectId", settings.ProjectID, "serviceId", settings.ServiceID, "err", err)
		} else if more {
			due = append(due, settings)
		}
	}
}

func (h *Handler) lifecycleStep(ctx context.Context, s *lifecycleSettings) (bool, error) {
	db := h.cloud.DB()
	var p Project
	found, err := db.C("project").Get(ctx, s.ProjectID, &p)
	if err != nil || !found || !p.IsEnabled() || !p.HasService(s.ServiceID) || s.NextRunAt == nil {
		return false, err
	}
	es, err := h.registryOf(ctx, &p, s.ServiceID, nil)
	if err != nil || es == nil || es.IsDisabled() {
		return false, err
	}
	if _, gone := es.DataGoneSince(); gone {
		return false, nil
	}
	var plan lifecyclePlan
	var history time.Time
	if s.RunID == "" {
		// No registry lock during a long index read. Validate the revision
		// again under the lock before committing the entire list.
		plan, history, err = h.planLifecycle(ctx, &p, es, s.Document, nil)
		if err != nil {
			return false, err
		}
	}
	var more bool
	err = db.WithTryAdvisoryLock(ctx, "registry:"+p.ID, func(ctx context.Context) error {
		var current lifecycleSettings
		found, err := db.C("registry_lifecycle").Get(ctx, s.key(), &current)
		if err != nil || !found || current.Revision != s.Revision || current.RunID != s.RunID || current.NextRunAt == nil {
			return err
		}
		if found, err := db.C("project").Get(ctx, p.ID, &p); err != nil || !found || !p.IsEnabled() || !p.HasService(es.ID) {
			return err
		}
		now, err := lifecycleClock(ctx, db)
		if err != nil || now.Before(*current.NextRunAt) {
			return err
		}
		var run lifecycleRun
		var batch lifecycleBatch
		var paused error
		var expired bool
		if s.RunID == "" {
			run = lifecycleRun{ID: pgdoc.NewID(), ProjectID: p.ID, ServiceID: es.ID, Revision: s.Revision,
				Status: "running", Total: len(plan.remove), StartedAt: now, HistorySince: history}
		} else {
			found, err := db.C("registry_lifecycle_runs").Get(ctx, s.RunID, &run)
			if err != nil || !found || run.Revision != s.Revision || run.ProjectID != p.ID || run.ServiceID != es.ID || run.Status != "running" {
				return err
			}
			expired = now.Sub(run.StartedAt) >= lifecycleInterval
			if !expired {
				batch, err = run.batch(ctx, db, run.done())
				if err != nil {
					return err
				}
				paused = h.applyLifecycleBatch(ctx, &p, es, s.Document, &run, &batch, now)
			}
		}
		err = db.WithTx(ctx, func(ctx context.Context) error {
			// Never restore rows after teardown, even if a request was in flight.
			var project Project
			found, err := db.C("project").GetForUpdate(ctx, p.ID, &project)
			if err != nil || !found || project.Status == StatusDeleted || project.Status == StatusDeleteInProgress {
				return err
			}
			if expired {
				// Yesterday's newest tags may be gone. Stay due and plan again
				// outside the lock rather than resume the old cutoff.
				if err := h.finishLifecycleRun(ctx, &p, &run, "cancelled", now); err != nil {
					return err
				}
				s.RunID, more = "", true
				return db.C("registry_lifecycle").Upsert(ctx, s.key(), s)
			}
			batches := db.C("registry_lifecycle_batches")
			if s.RunID == "" {
				for i := 0; i < len(plan.remove); i += lifecycleBatchSize {
					lines := plan.remove[i:min(i+lifecycleBatchSize, len(plan.remove))]
					b := lifecycleBatch{ID: run.batchID(i), ProjectID: p.ID, RunID: run.ID}
					for _, line := range lines {
						b.Lines = append(b.Lines, lifecycleLineOf(p.ID, line))
					}
					if _, err := batches.InsertOne(ctx, b); err != nil {
						return err
					}
				}
				s.RunID = run.ID
			} else {
				if err := batches.Upsert(ctx, batch.ID, batch); err != nil {
					return err
				}
				if err := forgetLifecycleTags(ctx, db, &run, batch.Lines); err != nil {
					return err
				}
			}
			more = run.done() < run.Total
			if more {
				if err := db.C("registry_lifecycle_runs").Upsert(ctx, run.ID, &run); err != nil {
					return err
				}
			} else {
				now, err := lifecycleClock(ctx, db)
				if err != nil {
					return err
				}
				if err := h.finishLifecycleRun(ctx, &p, &run, "finished", now); err != nil {
					return err
				}
				s.RunID, s.NextRunAt = "", new(now.Add(lifecycleInterval))
			}
			return db.C("registry_lifecycle").Upsert(ctx, s.key(), s)
		})
		return errors.Join(err, paused)
	})
	return more, err
}

func (h *Handler) finishLifecycleRun(ctx context.Context, p *Project, run *lifecycleRun, status string, now time.Time) error {
	run.Status, run.FinishedAt = status, &now
	if err := h.cloud.DB().C("registry_lifecycle_runs").Upsert(ctx, run.ID, run); err != nil {
		return err
	}
	ev := audit.SystemEvent()
	ev.EventContext, ev.ProjectID, ev.OrganizationID = audit.ContextProject, p.ID, p.OrganizationID
	ev.ResourceType, ev.ResourceID, ev.ResourceDisplayName = audit.ResourceProject, p.ID, p.Name
	ev.Action, ev.Outcome = audit.ActionDelete, audit.OutcomeSuccess
	ev.ResourceMetadata = map[string]any{"field": "registryLifecycleRun", "runId": run.ID, "serviceId": run.ServiceID,
		"revision": run.Revision, "status": status, "total": run.Total, "deleted": run.Deleted, "gone": run.Gone,
		"kept": run.Kept, "unknown": run.Unknown, "cancelled": run.Total - run.done()}
	return h.audit.Log(ctx, ev)
}

// A poll can commit a fresh push before the checkpoint. Only forget the
// version we actually removed, never an identical, more recent push.
func forgetLifecycleTags(ctx context.Context, db *pgdoc.DB, run *lifecycleRun, lines []lifecycleLine) error {
	var ids []string
	for _, line := range lines {
		if line.Status == "deleted" || line.Status == "gone" {
			ids = append(ids, run.ServiceID+"/"+run.ProjectID+"/"+line.Repository+":"+line.Tag)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	_, err := db.C("registry_tags").DeleteMany(ctx, pgdoc.M{"_id": pgdoc.M{"$in": ids}, "pushedAt": pgdoc.M{"$lte": run.StartedAt}})
	return err
}

func (h *Handler) applyLifecycleBatch(ctx context.Context, p *Project, es *externalservice.ExternalService, doc registryLifecycle, run *lifecycleRun, batch *lifecycleBatch, now time.Time) error {
	ctx, cancel := context.WithTimeout(ctx, registryLockWait)
	defer cancel()
	// Read the fence BEFORE the rows. A poll that overtakes us makes the
	// front refuse our Seen, even if a tag moved away and back to this digest.
	c, err := lifecycleCursor(ctx, h.cloud.DB(), es.ID, now)
	if err != nil || c.Seen == "" {
		return errors.Join(err, errors.New("no current registry activity report"))
	}
	reg, cfg, err := h.registryClient(es)
	if err != nil {
		return err
	}
	// Older fronts ignore check and resend the batch with the same Seen,
	// but do not guard signatures against a new alias of their subject.
	var check struct {
		Seen             string
		SignatureAliases bool
	}
	if _, err := reg.getJSONLimit(ctx, "/activity?check=1", "", &check, 1024); err != nil {
		return err
	}
	if !check.SignatureAliases {
		return errors.New("registry front does not support checked signature removal")
	}
	if check.Seen != c.Seen {
		return errors.New("waiting for the next registry activity report")
	}
	needs, err := h.registryNeeds(ctx, cfg.Host, p.ID)
	if err != nil {
		return err
	}
	for i := run.done() % lifecycleBatchSize; i < len(batch.Lines); i++ {
		if ctx.Err() != nil {
			break
		}
		line := &batch.Lines[i]
		status, err := h.applyLifecycleLine(ctx, es, doc, run, line, batch.Lines[:i], needs, c)
		switch status {
		case "":
			// A poll overtook us. Checkpoint only completed lines. The next
			// batch reads the new cursor and rechecks this same line.
			return err
		case "deleted":
			run.Deleted++
		case "gone":
			run.Gone++
		case "kept":
			run.Kept++
		case "unknown":
			run.Unknown++
		}
		line.Status = status
		if err != nil {
			return err
		}
	}
	return nil
}

func (h *Handler) applyLifecycleLine(ctx context.Context, es *externalservice.ExternalService, doc registryLifecycle, run *lifecycleRun, l *lifecycleLine, earlier []lifecycleLine, needs []registryNeed, c registryCursor) (string, error) {
	repo := run.ProjectID + "/" + l.Repository
	if !run.HistorySince.Equal(c.PullsSince) || !registry.InProject(run.ProjectID, repo) || !registry.ValidTag(l.Tag) ||
		strings.HasPrefix(l.Repository+"/", registry.FunctionsPath) || strings.HasPrefix(l.Tag, registry.PinPrefix) || !registryDigestRe.MatchString(l.Digest) {
		return "kept", nil
	}
	db := h.cloud.DB()
	var row lifecycleTagRow
	found, err := db.C("registry_tags").Get(ctx, es.ID+"/"+repo+":"+l.Tag, &row)
	if err != nil {
		return "", err
	}
	if !found || row.Removed || row.Digest != l.Digest || !row.tag(c.PullsSince).date().Equal(l.PushedAt) {
		return "kept", nil
	}
	reg, cfg, err := h.registryClient(es, registryAccess(repo, "pull", "delete"))
	if err != nil {
		return "", err
	}
	// Recheck holds and pull notes, never re-rank the remaining tags.
	policy, number := doc.policy(l.Repository, l.MirrorID)
	if l.Policy != number || l.Rule < 1 || l.Rule > len(policy.Rules) {
		return "kept", nil
	}
	if l.MirrorID != "" {
		var m registryMirror
		found, err := db.C("registry_mirrors").Get(ctx, es.ID+"/"+run.ProjectID+"/"+l.MirrorID, &m)
		if err != nil {
			return "", err
		}
		if !found || m.Host != l.MirrorID || !m.ready(cfg) || registry.MirrorName(run.ProjectID, repo, []string{m.Host}) == "" {
			return "kept", nil
		}
	}
	notPulled := policy.Rules[l.Rule-1].NotPulledDays != nil && l.Subject == ""
	if notPulled || slices.ContainsFunc(needs, func(n registryNeed) bool { return n.repository == repo && n.digest != "" }) {
		im, err := h.registryImage(ctx, reg, repo, l.Digest)
		if isOCIStatus(err, http.StatusNotFound) {
			return "kept", nil
		}
		if err != nil {
			return "", err
		}
		if im.partial || im.size == nil && l.MirrorID == "" || slices.ContainsFunc(needs, func(n registryNeed) bool { return n.of(repo, registryTag{l.Tag, l.Digest}, im) }) {
			return "kept", nil
		}
		if notPulled {
			var ids []string
			for _, digest := range im.digests {
				ids = append(ids, es.ID+"/"+repo+"@"+digest)
			}
			filter := pgdoc.M{"_id": pgdoc.M{"$in": ids}}
			if l.LastPulledAt != nil {
				filter["lastPulledAt"] = pgdoc.M{"$gt": *l.LastPulledAt}
			}
			if pulled, err := db.C("registry_pulls").Exists(ctx, filter); err != nil {
				return "", err
			} else if pulled {
				return "kept", nil
			}
		}
	} else if slices.ContainsFunc(needs, func(n registryNeed) bool { return n.repository == repo && n.tag == l.Tag }) {
		return "kept", nil
	}
	if l.Subject != "" {
		// The front checks pushes since c.Seen. Look for an alias at that
		// poll, excluding only removals in this not-yet-committed batch.
		var aliases []lifecycleTagRow
		if err := db.C("registry_tags").Find(ctx, pgdoc.M{"serviceId": es.ID, "repository": repo, "digest": l.Subject}, &aliases); err != nil {
			return "", err
		}
		for _, alias := range aliases {
			if !alias.Removed && !slices.ContainsFunc(earlier, func(prior lifecycleLine) bool {
				return prior.Repository == l.Repository && prior.Tag == alias.Tag && prior.Digest == l.Subject &&
					prior.PushedAt.Equal(alias.tag(c.PullsSince).date()) && (prior.Status == "deleted" || prior.Status == "gone")
			}) {
				return "kept", nil
			}
		}
	}
	return reg.removeLifecycleTag(ctx, repo, l, c.Seen, notPulled)
}

// Unlike the button this never follows a tag with a digest delete. Zot alone
// reclaims untagged images. A lost answer is not proof of deletion.
func (o *ociRegistry) removeLifecycleTag(ctx context.Context, repo string, line *lifecycleLine, seen string, notPulled bool) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, o.base+"/v2/"+repo+"/manifests/"+line.Tag, nil)
	if err != nil {
		return "", err
	}
	if err := o.authorize(req); err != nil {
		return "", err
	}
	req.Header.Set("Accept", manifestAccept)
	req.Header.Set("If-Match", line.Digest)
	req.Header.Set("Seen", seen)
	if notPulled {
		req.Header.Set("Not-Pulled", "1")
	}
	res, err := o.http.Do(req)
	if err != nil {
		return "unknown", err
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusAccepted, http.StatusOK:
		return "deleted", nil
	case http.StatusNotFound:
		return "gone", nil
	case http.StatusPreconditionFailed:
		if res.Header.Get("Stale-Seen") == "1" {
			return "", nil
		}
		return "kept", nil
	default:
		return "unknown", ociStatus{"DELETE " + req.URL.Path, res.StatusCode}
	}
}
