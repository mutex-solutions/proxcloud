package project

import (
	"context"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/function"
	"github.com/mutex-solutions/proxcloud/internal/cloud/registry"
	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// A request accepted just before pass expiry can wait for a write slot and
// then get a fresh forwarding timeout, even if its client disconnects.
const functionBuildWriteLifetime = sandbox.BuildTimeout + 2*registry.WritePhaseTimeout + time.Minute

func (h *Handler) functionBuildCleanups() *pgdoc.Store {
	return h.cloud.DB().C(registry.FunctionBuildCleanups)
}

func functionBuildRepository(project, repo string) string {
	fn, ok := strings.CutPrefix(repo, project+"/"+registry.FunctionsPath)
	if !ok || !function.ValidID(fn) || !registry.InProject(project, repo) {
		return ""
	}
	return fn
}

// Use hard expiry even after revocation: an older replica can still finish
// issuing a login it began creating before the attempt closed.
func (a buildAttempt) writerDrained(now time.Time) bool {
	return a.EndedAt != nil && !now.Before(a.DispatchedAt.Add(functionBuildWriteLifetime))
}

// One candidate per registry/repository/digest. Commit it before detagging:
// a lost DELETE reply must not lose the only reference to the manifest.
func (h *Handler) queueFunctionBuildImage(ctx context.Context, project, service, host, repo, digest string) error {
	c := registryCleanup{ID: service + "/" + repo + "@" + digest, ProjectID: project, ServiceID: service,
		Repository: repo, Digests: []string{digest}, CreatedAt: time.Now().UTC(), FunctionRegistryHost: host}
	if _, err := h.functionBuildCleanups().InsertOne(ctx, c); err != nil && !pgdoc.IsDup(err) {
		return err
	}
	return nil
}

// This runs even when the build offer is off. The build keeps its attempt
// history after function deletion, including the IDs of ambiguous pushes.
func (h *Handler) retireFunctionBuildTags(ctx context.Context) {
	if h.fns == nil || h.fnDeps == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, registryDeleteTimeout)
	defer cancel()
	var rows []buildRecord
	filter := pgdoc.M{"lastAttempt": pgdoc.M{"$exists": true}, "openAttempt": nil, "attemptTagsRetired": nil}
	if err := h.buildStore().Find(ctx, filter, &rows, pgdoc.Sort(pgdoc.SortKey{Field: "attemptTagCheck", Kind: pgdoc.KNum, NullsFirst: true}, pgdoc.Asc("_id")), pgdoc.Limit(128)); err != nil {
		slog.Warn("function builds: list attempts for tag cleanup", "err", err)
		return
	}
	for i := range rows {
		if ctx.Err() != nil {
			return
		}
		b := &rows[i]
		if _, err := h.buildStore().SetByID(ctx, b.ID, pgdoc.M{"attemptTagCheck": time.Now().Unix()}, nil); err != nil {
			continue
		}
		err := h.withRegistryLock(ctx, b.ProjectID, func() error {
			var current buildRecord
			found, err := h.buildStore().Get(ctx, b.ID, &current)
			if err != nil || !found || current.AttemptTagsRetired || current.OpenAttempt != "" || current.LastAttempt == nil {
				return err
			}
			done, err := h.retireBuildTags(ctx, &current)
			if err == nil && done {
				_, err = h.buildStore().SetFieldsOne(ctx, pgdoc.M{"_id": b.ID, "lastAttempt": current.LastAttempt, "openAttempt": nil}, pgdoc.M{"attemptTagsRetired": true}, nil)
			}
			return err
		})
		if err != nil {
			slog.Warn("function builds: attempt tag cleanup deferred", "build", b.ID, "err", err)
		}
	}
}

// Under the registry lock. A previous failed attempt cannot supply the
// current output, even if its push happened to produce the same digest.
func (h *Handler) retireBuildTags(ctx context.Context, b *buildRecord) (bool, error) {
	repo := b.repository()
	if functionBuildRepository(b.ProjectID, repo) == "" {
		return false, errors.New("invalid function build repository")
	}
	done := true
	for i, a := range b.Attempts {
		if !a.writerDrained(time.Now()) {
			done = false
			continue
		}
		if i == len(b.Attempts)-1 {
			switch b.State {
			case functionBuildBuilt, functionBuildBuilding:
				return false, nil
			case functionBuildDeploying:
				pinned, err := h.fnDeps.Exists(ctx, pgdoc.M{"_id": b.DeploymentID, "buildId": b.ID,
					"projectId": b.ProjectID, "functionId": b.FunctionID, "registryId": b.RegistryID,
					"image": b.digestImage(), "pinning": nil, "unpin": nil, "state": pgdoc.M{"$ne": depFailed}})
				if err != nil || !pinned {
					return false, err
				}
			case functionBuildQueued, functionBuildFailed, functionBuildSuperseded, functionBuildDeployed:
			default:
				return false, errors.New("unknown function build state")
			}
		}
		if _, err := hex.DecodeString(a.ID); len(a.ID) != 24 || err != nil {
			return false, errors.New("invalid function build attempt ID")
		}
		id, host := a.RegistryID, a.RegistryHost
		if id == "" && host == "" { // rows dispatched before per-attempt bindings
			id, host = b.RegistryID, b.RegistryHost
		}
		if err := h.retireBuildTag(ctx, b.ProjectID, id, host, repo, functionBuildTag(a.ID)); err != nil {
			return false, err
		}
	}
	return done, nil
}

func (h *Handler) retireBuildTag(ctx context.Context, project, service, host, repo, tag string) error {
	if service == "" || host == "" {
		return errors.New("missing function build registry binding")
	}
	es, err := h.esSvc.Get(ctx, service)
	if errors.Is(err, externalservice.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, gone := es.DataGoneSince(); gone {
		return nil
	}
	reg, cfg, err := h.registryClient(es, registryAccess(repo, "pull", "delete"))
	if err != nil {
		return err
	}
	if !es.IsRegistry() || es.OwningInstallation() == "" || cfg.Host != host {
		return errors.New("function build registry binding changed")
	}
	digests, err := reg.manifestDigests(ctx, repo, []string{tag})
	if err != nil || digests[0] == "" {
		return err
	}
	if !digestRe.MatchString(digests[0]) {
		return errors.New("invalid function build manifest digest")
	}
	if err := h.queueFunctionBuildImage(ctx, project, es.ID, host, repo, digests[0]); err != nil {
		return err
	}
	return reg.remove(ctx, repo, tag)
}

// Only delete a candidate from the managed registry and repository it names.
func (c *registryCleanup) functionBuildScope(es *externalservice.ExternalService, host string) string {
	fn := functionBuildRepository(c.ProjectID, c.Repository)
	if c.ServiceID != es.ID || c.FunctionRegistryHost != host || !es.IsRegistry() || es.OwningInstallation() == "" ||
		len(c.Digests) != 1 || !digestRe.MatchString(c.Digests[0]) || c.ID != es.ID+"/"+c.Repository+"@"+c.Digests[0] {
		return ""
	}
	return fn
}

// Under the registry lock (deployment pins) and the shared admission lock
// (writers), including during a rolling upgrade.
// A build may finish or claim a deployment, but nobody can start a new writer
// before the last reference check and the digest delete have both finished.
func (h *Handler) cleanFunctionBuildImage(ctx context.Context, reg *ociRegistry, es *externalservice.ExternalService, host string, c *registryCleanup) error {
	fn := c.functionBuildScope(es, host)
	if fn == "" {
		return errors.New("invalid function build image cleanup scope")
	}
	if h.fns == nil || h.fnDeps == nil {
		return errors.New("function records unavailable for image cleanup")
	}
	digest := c.Digests[0]
	return h.fns.DB().WithTryAdvisoryLock(ctx, functionBuildAdmissionLock, func(tc context.Context) error {
		now := time.Now()
		var builds []buildRecord
		if err := h.buildStore().Find(tc, pgdoc.M{"projectId": c.ProjectID, "functionId": fn, "$or": []pgdoc.M{
			{"openAttempt": pgdoc.M{"$exists": true}},
			{"lastAttempt": pgdoc.M{"$gt": now.Add(-functionBuildWriteLifetime)}},
			{"registryId": es.ID, "digest": digest, "state": pgdoc.M{"$in": []string{string(functionBuildBuilt), string(functionBuildDeploying)}}},
		}}, &builds); err != nil {
			return err
		}
		for _, b := range builds {
			if b.OpenAttempt != "" || b.RegistryID == es.ID && b.Digest == digest && (b.State == functionBuildBuilt || b.State == functionBuildDeploying) ||
				slices.ContainsFunc(b.Attempts, func(a buildAttempt) bool { return !a.writerDrained(now) }) {
				return nil
			}
		}
		needs, err := h.registryNeeds(tc, host, c.ProjectID)
		if err != nil {
			return err
		}
		needed := func(n registryNeed) bool { return n.repository == c.Repository && n.digest == digest }
		if slices.ContainsFunc(needs, needed) {
			return nil
		}
		// The function's serving snapshot is authoritative even if an old
		// deployment record is missing. Other functions can use this repo too.
		var fns []functionDoc
		if err := h.fns.Find(tc, pgdoc.M{"projectId": c.ProjectID}, &fns); err != nil {
			return err
		}
		for _, f := range fns {
			if n, ok := registryReference(host, f.Image); ok && needed(n) {
				return nil
			}
		}
		// Do not mistake a truncated listing or a failed read of a listed
		// tag for proof that no tag names this digest.
		var listed struct {
			Name string   `json:"name"`
			Tags []string `json:"tags"`
		}
		hdr, err := reg.getJSON(ctx, "/v2/"+c.Repository+"/tags/list", "", &listed)
		if isOCIStatus(err, http.StatusNotFound) {
			refs, err := reg.manifestDigests(ctx, c.Repository, []string{digest})
			if err != nil {
				return err
			}
			if refs[0] != "" {
				return errors.New("function build manifest exists without a repository listing")
			}
		} else {
			if err != nil {
				return err
			}
			if listed.Name != c.Repository || hdr.Get("Link") != "" || slices.ContainsFunc(listed.Tags, func(tag string) bool { return !registry.ValidTag(tag) }) {
				return errors.New("incomplete function build tag listing")
			}
			refs, err := reg.manifestDigests(ctx, c.Repository, listed.Tags)
			if err != nil {
				return err
			}
			if slices.Contains(refs, "") || slices.Contains(refs, digest) {
				return nil
			}
			if err := reg.remove(ctx, c.Repository, digest); err != nil {
				return err
			}
		}
		_, err = h.functionBuildCleanups().DeleteByID(tc, c.ID)
		return err
	})
}
