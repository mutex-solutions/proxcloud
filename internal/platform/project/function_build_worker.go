package project

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/registry"
	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/githubapp"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// A pass spends a bounded amount of time on each phase. Rotate blocked
// records behind others without changing their creation or attempt clocks.
func (h *Handler) advanceBuilds(ctx context.Context) {
	for _, state := range []functionBuildState{functionBuildBuilt, functionBuildQueued} {
		if h.buildExecutor == nil || h.buildLimit <= 0 || h.regTokens == nil {
			return
		}
		filter := pgdoc.M{"projectId": pgdoc.M{"$in": slices.Collect(maps.Keys(h.buildProjects))}, "state": string(state)}
		var rows []buildRecord
		if err := h.buildStore().Find(ctx, filter, &rows, pgdoc.Sort(pgdoc.SortKey{Field: "checkedAt", Kind: pgdoc.KNum, NullsFirst: true}, pgdoc.AscK("createdAt", pgdoc.KTime)), pgdoc.Limit(16)); err != nil {
			slog.Warn("function builds: queue unavailable")
			continue
		}
		for i := range rows {
			if ctx.Err() != nil {
				return
			}
			b := &rows[i]
			if _, err := h.buildStore().SetByID(ctx, b.ID, pgdoc.M{"checkedAt": time.Now().Unix()}, nil); err != nil {
				continue
			}
			var fn functionDoc
			ok, err := h.fns.Get(ctx, b.FunctionID, &fn)
			if err != nil || !ok || !b.matches(&fn) {
				continue
			}
			if state == functionBuildBuilt {
				err = h.deployBuild(ctx, &fn, b)
			} else {
				err = h.launchAttempt(ctx, &fn, b)
			}
			if err != nil && err != errBuildDeferred {
				slog.Warn("function builds: transition deferred", "build", b.ID, "state", state)
			}
		}
	}
}

// Kept stable across rolling upgrades: registry cleanup must serialize with
// older replicas that can still admit build writers.
const functionBuildAdmissionLock = "function-builds:site"

// No network call to GitHub or a cluster happens under the admission locks.
// Recheck the current choice inside the transaction, and commit a unique
// attempt and a pending usage row *before* asking for any credentials.
func (h *Handler) launchAttempt(ctx context.Context, fn *functionDoc, b *buildRecord) error {
	c, err := h.buildCaller(ctx, fn)
	if err != nil {
		return err
	}
	reg, host, err := h.buildRegistry(ctx, fn, c.proj)
	if err != nil {
		return err
	}
	b.RegistryID, b.RegistryHost = reg, host
	if !b.admit(fn, nil, h.buildLimit, time.Now().UTC()) {
		return errBuildDeferred
	}
	proposed := b.job()
	if enabled, _ := h.buildOffer(ctx, proposed); !enabled {
		return errBuildDeferred
	}
	if err := h.buildExecutor.Fence(ctx, proposed); err != nil {
		return errBuildDeferred
	}
	var client *githubapp.Client
	var installation int64
	var grantStamp string
	var repo githubapp.Repository
	err = h.withSource(ctx, fn, func(tc context.Context, step ghStep, cur *functionDoc, id int64, r githubapp.Repository) error {
		if err := h.sandboxBillingGate(tc, step.project); err != nil {
			return err
		}
		if enabled, _ := h.buildOffer(tc, proposed); !enabled {
			return errBuildDeferred
		}
		if err := h.fns.DB().LockXact(tc, functionBuildAdmissionLock); err != nil {
			return err
		}
		// withSource already holds the project lock; site serializes cross-project starts.
		var current buildRecord
		found, err := h.buildStore().GetForUpdate(tc, b.ID, &current)
		if err != nil || !found {
			return cmp.Or(err, errBuildDeferred)
		}
		// Use one clock across replicas. A fast portal must not age another
		// replica's starts out of the rolling hour before they expire.
		tx, err := h.fns.DB().Tx(tc)
		if err != nil {
			return err
		}
		var at time.Time
		if err := tx.QueryRow(tc, "SELECT clock_timestamp()").Scan(&at); err != nil {
			return err
		}
		now := at.UTC()
		var rows []buildRecord
		filter := pgdoc.M{"$or": []pgdoc.M{{"openAttempt": pgdoc.M{"$exists": true}}, {"projectId": fn.ProjectID, "lastAttempt": pgdoc.M{"$gt": now.Add(-time.Hour)}}}}
		if err := h.buildStore().Find(tc, filter, &rows); err != nil {
			return err
		}
		if !current.admit(cur, rows, h.buildLimit, now) {
			return errBuildDeferred
		}
		if n := len(current.Attempts); n > 1 {
			previous := &current.Attempts[n-2]
			if previous.RegistryID == "" && previous.RegistryHost == "" {
				previous.RegistryID, previous.RegistryHost = current.RegistryID, current.RegistryHost
			}
		}
		current.RegistryID, current.RegistryHost = reg, host
		a := current.activeAttempt()
		a.ID, current.OpenAttempt = proposed.AttemptID, proposed.AttemptID
		a.RegistryID, a.RegistryHost = reg, host
		current.AttemptTagsRetired = false
		if err := h.saveAttempt(tc, &current, now); err != nil {
			return err
		}
		*b = current
		client, installation, repo = step.client, id, r
		grantStamp = step.grantStamp
		return nil
	})
	if err != nil || client == nil {
		return err
	}
	job := b.job()
	network, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	access, err := client.Open(network, installation, repo)
	if err != nil {
		if errors.Is(err, githubapp.ErrInstallation) {
			return h.dropBuildInstallation(ctx, fn.ProjectID, grantStamp, installation)
		}
		return errBuildDeferred
	}
	archive, err := access.Archive(network, b.Commit)
	if err != nil {
		return errBuildDeferred
	}
	// The token is for one registry, repository, tag and attempt only. It
	// commits before pod creation and is revoked on every terminal observation.
	expires := job.DispatchedAt.Add(sandbox.BuildTimeout)
	tag := functionBuildTag(job.AttemptID)
	if !registry.InProject(b.ProjectID, b.repository()) || !registry.ValidTag(tag) {
		return errBuildDeferred
	}
	token, err := h.newRegistryToken(network, &registryToken{ProjectID: b.ProjectID, RegistryID: b.RegistryID, Kind: registry.KindBuild, Name: job.AttemptID, Push: true, Repository: b.repository(), Tag: tag, RefID: job.AttemptID, ExpiresAt: &expires})
	if err != nil {
		return errBuildDeferred
	}
	push := registryDockerAuth(b.RegistryHost, "build", token)
	if err := h.buildExecutor.Fence(network, job); err != nil {
		return errBuildDeferred
	}
	// Serialize this last, create-only call against rotation and disconnection.
	// A lost reply never repeats Start: Observe reconciles its unique name.
	return h.withSandboxStart(network, job.ServiceID, func(tc context.Context) error {
		return h.withSource(tc, fn, func(tc context.Context, step ghStep, cur *functionDoc, _ int64, _ githubapp.Repository) error {
			if err := h.sandboxBillingGate(tc, step.project); err != nil {
				return err
			}
			reg, host, err := h.buildRegistry(tc, cur, step.project)
			if err != nil || reg != b.RegistryID || host != b.RegistryHost {
				return cmp.Or(err, errBuildDeferred)
			}
			var current buildRecord
			ok, err := h.buildStore().GetForUpdate(tc, b.ID, &current)
			if err != nil || !ok || !current.matches(cur) || current.State != functionBuildBuilding || current.job() != job {
				return cmp.Or(err, errBuildDeferred)
			}
			if enabled, _ := h.buildOffer(tc, job); !enabled {
				return errBuildDeferred
			}
			uid, err := h.buildExecutor.Start(tc, job, archive, push)
			if err != nil || uid == "" {
				return errBuildDeferred
			}
			current.activeAttempt().PodUID = uid
			_, err = h.buildStore().Replace(tc, b.ID, &current)
			return err
		})
	})
}

func (h *Handler) watchBuilds(ctx context.Context) {
	var rows []buildRecord
	if err := h.buildStore().Find(ctx, pgdoc.M{"openAttempt": pgdoc.M{"$exists": true}}, &rows); err != nil {
		slog.Warn("function builds: open attempts unavailable")
		return
	}
	for i := range rows {
		if ctx.Err() != nil {
			return
		}
		watch, cancel := context.WithTimeout(ctx, 12*time.Second)
		if err := h.watchAttempt(watch, &rows[i]); err != nil {
			slog.Warn("function builds: observation deferred", "build", rows[i].ID)
		}
		cancel()
	}
}
func (h *Handler) watchAttempt(ctx context.Context, b *buildRecord) error {
	job := b.job()
	if b.activeAttempt() == nil {
		return errBuildDeferred
	}
	o, err := h.buildExecutor.Observe(ctx, job)
	if err != nil {
		return err
	}
	_, disabled := h.buildOffer(ctx, job)
	now := time.Now().UTC()
	stop := false
	err = h.fns.DB().WithTx(ctx, func(tc context.Context) error {
		var fn functionDoc
		exists, err := h.fns.GetForUpdate(tc, b.FunctionID, &fn)
		if err != nil {
			return err
		}
		var current buildRecord
		found, err := h.buildStore().GetForUpdate(tc, b.ID, &current)
		if err != nil || !found || current.OpenAttempt != job.AttemptID {
			return err
		}
		if !exists || disabled {
			current.State, current.EndedAt = functionBuildSuperseded, &now
		}
		// A missing read started before the create reply was recorded is
		// not proof that the newly recorded pod has vanished.
		if o.Missing && current.job().PodUID != job.PodUID {
			return nil
		}
		if !current.observe(o, now) {
			return nil
		}
		if a := current.activeAttempt(); a != nil {
			stop = current.State == functionBuildSuperseded || now.Sub(a.DispatchedAt) > sandbox.BuildTimeout || (a.RunningSince == nil && now.Sub(a.DispatchedAt) > 4*time.Minute)
			job = current.job()
		}
		if current.State == functionBuildFailed && current.matches(&fn) && fn.Image == "" {
			if _, err := h.fns.SetByID(tc, fn.ID, pgdoc.M{"lastError": current.Reason}, nil); err != nil {
				return err
			}
		}
		return h.saveAttempt(tc, &current, now)
	})
	if err == nil && stop {
		return h.buildExecutor.Stop(ctx, job)
	}
	return err
}
