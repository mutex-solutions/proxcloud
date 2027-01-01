package project

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/mutex-solutions/proxcloud/internal/githubapp"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

type buildView struct {
	ID         string             `json:"id"`
	State      functionBuildState `json:"state"`
	Trigger    string             `json:"trigger"`
	Repository string             `json:"repository"`
	sourceChoice
	Commit       string     `json:"commit"`
	Digest       string     `json:"digest,omitempty"`
	DeploymentID string     `json:"deploymentId,omitempty"`
	Reason       string     `json:"reason,omitempty"`
	CreatedAt    time.Time  `json:"createdAt"`
	EndedAt      *time.Time `json:"endedAt,omitempty"`
}
type buildRecord struct {
	buildView
	FunctionID         string         `json:"functionId"`
	ProjectID          string         `json:"projectId"`
	ServiceID          string         `json:"serviceId"`
	Region             string         `json:"region"`
	Revision           string         `json:"revision"`
	RegistryID         string         `json:"registryId,omitempty"`
	RegistryHost       string         `json:"registryHost,omitempty"`
	Attempts           []buildAttempt `json:"attempts,omitempty"`
	OpenAttempt        string         `json:"openAttempt,omitempty"`
	LastAttempt        *time.Time     `json:"lastAttempt,omitempty"`
	CheckedAt          int64          `json:"checkedAt"`
	CleanupPending     bool           `json:"cleanupPending,omitempty"`
	AttemptTagsRetired bool           `json:"attemptTagsRetired,omitempty"`
	AttemptTagCheck    int64          `json:"attemptTagCheck,omitempty"`
}

func (h *Handler) buildStore() *pgdoc.Store { return h.fns.DB().C("function_builds") }
func (h *Handler) supersedeBuilds(ctx context.Context, fn string) error {
	_, err := h.buildStore().SetFields(ctx, pgdoc.M{"functionId": fn, "state": pgdoc.M{"$in": []string{string(functionBuildQueued), string(functionBuildBuilding), string(functionBuildBuilt)}}}, pgdoc.M{"state": functionBuildSuperseded, "endedAt": time.Now().UTC()}, []string{"reason"})
	return err
}
func (h *Handler) functionBuilds(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	id := chi.URLParam(r, "id")
	if !h.buildProjects[id] {
		httpx.WriteError(w, ghOff)
		return
	}
	perm := rbac.ProjectCloudResourceRead
	manual := r.Method == http.MethodPost
	if manual {
		perm = rbac.ProjectCloudResourceManage
	}
	if !h.ghVisible(w, r, id, perm) {
		return
	}
	c, ok := h.functionCaller(w, r, perm)
	if !ok {
		return
	}
	fn, ok := h.functionOf(w, r, c)
	if !ok {
		return
	}
	ctx := r.Context()
	if manual {
		if !h.functionSourceOffered(w, c, fn.SourceBuild) {
			return
		}
		if err := h.functionUsageGate(ctx, c); err != nil {
			h.functionFail(w, err)
			return
		}
	}
	items := []buildView{}
	err := h.ghStep(ctx, id, perm, func(tc context.Context, step ghStep) error {
		if !manual {
			return h.buildStore().Find(tc, pgdoc.M{"projectId": id, "functionId": fn.ID}, &items, pgdoc.Sort(pgdoc.DescK("createdAt", pgdoc.KTime)), pgdoc.Limit(20))
		}
		sel, err := step.grant(tc, h.policy)
		if err != nil {
			return err
		}
		var cur functionDoc
		ok, err := h.fns.GetForUpdate(tc, fn.ID, &cur)
		if err != nil {
			return err
		}
		if !ok || cur.ProjectID != id || cur.SourceBuild == nil || cur.Suspended || cur.SourceBuild.key() != fn.SourceBuild.key() {
			return conflict("function source unavailable or changed")
		}
		if _, _, ok := cur.SourceBuild.selection(sel); !ok {
			return conflict("repository no longer connected")
		}
		if err := h.checkBuildSourceOffer(tc, step.project, cur.ServiceID, cur.SourceBuild); err != nil {
			return err
		}
		cur.SourceBuild.reset(false)
		if err := h.supersedeBuilds(tc, fn.ID); err != nil {
			return err
		}
		_, err = h.fns.SetByID(tc, fn.ID, pgdoc.M{"sourceBuild": cur.SourceBuild}, []string{"lastError"})
		return err
	})
	if httpx.WriteError(w, err) {
		return
	}
	if manual {
		h.functionAudit(c, fn, nil, "CLOUD_RESOURCE_ACTION", "BUILD_LATEST")
		httpx.OK(w, map[string]bool{"requested": true})
		return
	}
	httpx.OK(w, items)
}

var buildCommit = regexp.MustCompile(`^[0-9a-f]{40}$`)

// applyHead runs on the freshly locked source. A repeated SHA (including a
// previously failed build) or a 304 is not an instruction to retry.
func (s *buildSource) applyHead(fn *functionDoc, observed buildSource, sha, etag string, readErr error, now time.Time) (*buildRecord, bool) {
	if s == nil || *s != observed || s.Paused || fn.Suspended || (!s.Manual && !s.AutoDeploy) || s.Revision == "" {
		return nil, false
	}
	if readErr == nil && ((sha == "" && (s.ETag == "" || s.Head == "")) || (sha != "" && !buildCommit.MatchString(sha)) || len(etag) > 512 || strings.ContainsAny(etag, "\r\n\x00")) {
		readErr = githubapp.ErrResponse
	}
	if readErr != nil {
		s.Failures = min(6, s.Failures+1)
		delay := (30 * time.Second) << s.Failures
		var status *githubapp.StatusError
		if errors.As(readErr, &status) {
			delay = max(delay, status.RetryAfter)
		}
		s.NextPoll = now.Add(delay).Unix()
		s.SourceError = "could not read branch head"
		if errors.Is(readErr, githubapp.ErrRepository) || errors.Is(readErr, githubapp.ErrInstallation) {
			s.reset(true)
			s.SourceError = "repository or installation changed; reconnect GitHub"
		}
		return nil, true
	}
	s.NextPoll, s.Failures, s.SourceError, s.ETag = now.Add(30*time.Second).Unix(), 0, "", etag
	if sha == "" || sha == s.Head {
		return nil, true
	}
	next, queued, ok := queueFunctionBuild(s.key(), nil, functionBuild{ID: pgdoc.NewID(), FunctionID: fn.ID, Revision: observed.Revision})
	if !ok {
		return nil, false
	}
	trigger := "push"
	if s.Manual {
		trigger = "manual"
	}
	s.Head, s.BuildID, s.Manual = sha, next.BuildID, false
	return &buildRecord{
		FunctionID: fn.ID, ProjectID: fn.ProjectID, ServiceID: fn.ServiceID, Region: fn.Region, Revision: s.Revision,
		buildView: buildView{ID: s.BuildID, State: queued[0].State, Trigger: trigger, Repository: s.Repository, sourceChoice: s.sourceChoice, Commit: sha, CreatedAt: now},
	}, true
}

// withSource checks authority under the same locks on both sides of a
// network read. Lost grants are committed as a pause, never rolled back by
// returning an authorization error from the transaction.
func (h *Handler) withSource(ctx context.Context, fn *functionDoc, work func(context.Context, ghStep, *functionDoc, int64, githubapp.Repository) error) error {
	if !h.buildProjects[fn.ProjectID] {
		return ghOff
	}
	return h.withBuildApp(ctx, fn.ProjectID, "", func(tc context.Context, step ghStep) error {
		if !step.project.HasService(fn.ServiceID) {
			return ghOff
		}
		sel, err := step.grant(tc, h.policy)
		if err != nil {
			return err
		}
		var cur functionDoc
		ok, err := h.fns.GetForUpdate(tc, fn.ID, &cur)
		if err != nil {
			return err
		}
		if !ok || cur.ProjectID != fn.ProjectID || cur.ServiceID != fn.ServiceID || cur.SourceBuild == nil || cur.SourceBuild.key() != fn.SourceBuild.key() || cur.Suspended || cur.SourceBuild.Paused {
			return nil
		}
		inst, repo, ok := cur.SourceBuild.selection(sel)
		if !ok {
			cur.SourceBuild.reset(true)
			cur.SourceBuild.SourceError = "repository no longer connected"
			if err := h.supersedeBuilds(tc, cur.ID); err != nil {
				return err
			}
			_, err = h.fns.SetByID(tc, cur.ID, pgdoc.M{"sourceBuild": cur.SourceBuild}, nil)
			return err
		}
		return work(tc, step, &cur, inst, repo)
	})
}
func (h *Handler) pollFunction(ctx context.Context, fn *functionDoc) error {
	var client *githubapp.Client
	var inst int64
	var repo githubapp.Repository
	var p *Project
	var grantStamp string
	var observed buildSource
	err := h.withSource(ctx, fn, func(tc context.Context, step ghStep, cur *functionDoc, id int64, r githubapp.Repository) error {
		s := cur.SourceBuild
		if s.NextPoll > time.Now().Unix() || (!s.Manual && !s.AutoDeploy) {
			return nil
		}
		// Reserve a short read window. A crash retries after this deadline; a late
		// response loses to a newer reservation even when the SHA has not changed.
		s.NextPoll = time.Now().Add(time.Minute).Unix()
		client, inst, repo, p, observed = step.client, id, r, step.project, *s
		grantStamp = step.grantStamp
		_, err := h.fns.SetByID(tc, cur.ID, pgdoc.M{"sourceBuild": s}, nil)
		return err
	})
	if err != nil || client == nil {
		return err
	}
	es, fs, err := h.functionSvc(ctx, fn.ServiceID)
	if err != nil {
		return err
	}
	if !h.functionsOffered(es, fs) || h.sandboxBillingGate(ctx, p) != nil || h.checkBuildSourceOffer(ctx, p, fn.ServiceID, &observed) != nil {
		return nil
	}
	network, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var sha, etag string
	access, readErr := client.Open(network, inst, repo)
	if readErr == nil {
		sha, etag, readErr = access.Head(network, "refs/heads/"+observed.Branch, observed.ETag)
	}
	if errors.Is(readErr, githubapp.ErrInstallation) {
		return h.dropBuildInstallation(ctx, fn.ProjectID, grantStamp, inst)
	}
	return h.withSource(ctx, fn, func(tc context.Context, step ghStep, cur *functionDoc, _ int64, _ githubapp.Repository) error {
		s := cur.SourceBuild
		// A site can withdraw Buildpacks while the branch request is in flight.
		if h.checkBuildSourceOffer(tc, step.project, cur.ServiceID, s) != nil {
			return nil
		}
		b, changed := s.applyHead(cur, observed, sha, etag, readErr, time.Now().UTC())
		if !changed {
			return nil
		}
		if b != nil || s.Paused {
			if err := h.supersedeBuilds(tc, fn.ID); err != nil {
				return err
			}
		}
		var unset []string
		if b != nil {
			if _, err := h.buildStore().InsertOne(tc, b); err != nil {
				return err
			}
			if cur.Image == "" {
				unset = []string{"lastError"}
			}
		}
		_, err := h.fns.SetByID(tc, fn.ID, pgdoc.M{"sourceBuild": s}, unset)
		return err
	})
}

func (h *Handler) SyncFunctionBuilds(ctx context.Context) {
	if h.fns == nil || !h.fnScheduler || h.functionFor == nil || pgdoc.RejectInheritedTransaction(ctx) != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	if h.buildExecutor != nil {
		h.watchBuilds(ctx)
		h.cleanBuilds(ctx)
	}
	if len(h.buildProjects) == 0 {
		return
	}
	poll, done := context.WithTimeout(ctx, 25*time.Second)
	h.pollBuildSources(poll)
	done()
	h.advanceBuilds(ctx)
}

func (h *Handler) pollBuildSources(ctx context.Context) {
	filter := pgdoc.M{"projectId": pgdoc.M{"$in": slices.Collect(maps.Keys(h.buildProjects))}, "sourceBuild.nextPoll": pgdoc.M{"$lte": time.Now().Unix()}, "sourceBuild.paused": false, "suspended": pgdoc.M{"$ne": true}, "$or": []pgdoc.M{{"sourceBuild.manual": true}, {"sourceBuild.autoDeploy": true}}}
	var fns []functionDoc
	if err := h.fns.Find(ctx, filter, &fns, pgdoc.Sort(pgdoc.AscK("sourceBuild.nextPoll", pgdoc.KNum), pgdoc.Asc("_id")), pgdoc.Limit(32)); err != nil {
		slog.Warn("function builds: failed to list due sources")
		return
	}
	for i := range fns {
		if ctx.Err() != nil {
			return
		}
		if err := h.pollFunction(ctx, &fns[i]); err != nil {
			slog.Warn("function builds: poll deferred", "function", fns[i].ID)
		}
	}
}
