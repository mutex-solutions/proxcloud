package project

import (
	"cmp"
	"context"
	"errors"
	"reflect"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/function"
	"github.com/mutex-solutions/proxcloud/internal/cloud/registry"
	"github.com/mutex-solutions/proxcloud/internal/githubapp"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

var errBuildDeferred = errors.New("function build not ready for this transition")

func (b *buildRecord) transition() functionBuild {
	return functionBuild{ID: b.ID, State: b.State, FunctionID: b.FunctionID, Revision: b.Revision, DeploymentID: b.DeploymentID, Digest: b.Digest, Reason: b.Reason}
}
func (b *buildRecord) matches(fn *functionDoc) bool {
	s := fn.SourceBuild
	return s != nil && !s.Paused && !fn.Suspended && fn.ImageFollow == nil &&
		b.ID != "" && s.BuildID == b.ID && s.Revision != "" && s.Revision == b.Revision &&
		b.ProjectID == fn.ProjectID && b.FunctionID == fn.ID && b.ServiceID == fn.ServiceID &&
		b.sourceChoice == s.sourceChoice && b.Repository == s.Repository && b.Commit == s.Head && buildCommit.MatchString(b.Commit)
}
func (b *buildRecord) repository() string {
	return b.ProjectID + "/" + registry.FunctionsPath + b.FunctionID
}

// Select the managed registry paired with this function's provider, not the
// first registry in a multi-location project. The same binding must hold at
// dispatch and in the rollout claim, including the original registry host.
func (h *Handler) buildRegistry(ctx context.Context, fn *functionDoc, p *Project) (id, host string, err error) {
	sb, err := h.esSvc.Get(ctx, fn.ServiceID)
	if err != nil {
		return "", "", err
	}
	site := sb.OwningInstallation()
	if site == "" || !sb.IsSandbox() || sb.IsDisabled() || !sb.SandboxConfig().Shared || !p.HasService(sb.ID) {
		return "", "", errBuildDeferred
	}
	var row struct {
		Status struct {
			Providers struct{ Sandbox, Registry string }
		}
	}
	ok, err := h.fns.DB().C("platformInstallation").Get(ctx, site, &row)
	if err != nil {
		return "", "", err
	}
	id = row.Status.Providers.Registry
	if !ok || row.Status.Providers.Sandbox != sb.ID || id == "" || !p.HasService(id) || p.ServiceRegion(id) != p.ServiceRegion(sb.ID) {
		return "", "", errBuildDeferred
	}
	reg, err := h.esSvc.Get(ctx, id)
	if err != nil {
		return "", "", err
	}
	if reg.IsDisabled() || !reg.IsRegistry() || reg.OwningInstallation() != site {
		return "", "", errBuildDeferred
	}
	cfg, err := reg.RegistryConfig()
	if err != nil || !cfg.Functions || cfg.Host == "" {
		return "", "", errBuildDeferred
	}
	return id, cfg.Host, nil
}
func (h *Handler) buildCaller(ctx context.Context, fn *functionDoc) (*fnCaller, error) {
	p, err := h.svc.repo.FindByID(ctx, fn.ProjectID)
	if err != nil {
		return nil, err
	}
	if p == nil || !p.HasService(fn.ServiceID) {
		return nil, errBuildDeferred
	}
	es, fs, err := h.functionSvc(ctx, fn.ServiceID)
	if err != nil {
		return nil, err
	}
	if !h.functionsOffered(es, fs) {
		return nil, errBuildDeferred
	}
	c := &fnCaller{proj: p, es: es, fs: fs}
	return c, h.functionUsageGate(ctx, c)
}
func (b *buildRecord) digestImage() string {
	if b.RegistryHost == "" || b.RegistryID == "" || !function.ValidID(b.FunctionID) || !registry.InProject(b.ProjectID, b.repository()) || !digestRe.MatchString(b.Digest) || b.OpenAttempt != "" || len(b.Attempts) == 0 {
		return ""
	}
	a := b.Attempts[len(b.Attempts)-1]
	if a.ID == "" || a.PodUID == "" || a.EndedAt == nil || a.Digest != b.Digest {
		return ""
	}
	return b.RegistryHost + "/" + b.repository() + "@" + b.Digest
}

// bindDeployment is called only with the function and build locked and the
// grant freshly checked. Never copy a tag or a former external pull login.
func (b *buildRecord) bindDeployment(fn, observed *functionDoc, dep *functionDeployment) bool {
	if !b.matches(fn) || b.RegistryID == "" || dep.RegistryID != b.RegistryID || dep.FunctionID != fn.ID || dep.ProjectID != fn.ProjectID || dep.Image == "" || dep.Image != b.digestImage() || dep.RegistryAuth != nil || dep.State != depDeploying || !dep.Pinning {
		return false
	}
	// Check the proposed image, not the overrides still needed by the serving image.
	if validateFunctionBuildLauncher(fn.SourceBuild, function.Spec{Snapshot: dep.Snapshot}) != nil {
		return false
	}
	settings := fn.CurrentDeploymentID == observed.CurrentDeploymentID && fn.DeploySeq == observed.DeploySeq && reflect.DeepEqual(fn.Spec, observed.Spec)
	checks := functionBuildHandoverChecks{Paused: fn.SourceBuild.Paused, FunctionSuspended: fn.Suspended, LinkHoldsRepository: true, SettingsMatch: settings, RolloutBusy: fn.DeployingID != ""}
	next, ok := attachFunctionBuildDeployment(b.transition(), fn.SourceBuild.key(), checks, dep.ID)
	if !ok {
		return false
	}
	b.State, b.DeploymentID = next.State, next.DeploymentID
	dep.BuildID, dep.Commit = b.ID, b.Commit
	return true
}

// A Buildpacks image starts through its own launcher, which sets up the
// language runtime and picks the process. A command replaces that launcher and
// args change what it starts, so neither goes with such a source. A Dockerfile
// source, or none, takes both.
func validateFunctionBuildLauncher(source *buildSource, spec function.Spec) error {
	if source.usesBuildpacks() && (len(spec.Command) > 0 || len(spec.Args) > 0) {
		return httpx.BadRequest("source: a function built with Buildpacks starts with its image's launcher: remove command and args")
	}
	return nil
}
func (h *Handler) deployBuild(ctx context.Context, fn *functionDoc, b *buildRecord) error {
	if err := pgdoc.RejectInheritedTransaction(ctx); err != nil {
		return err
	}
	if !b.matches(fn) || b.State != functionBuildBuilt || fn.DeployingID != "" || b.digestImage() == "" {
		return errBuildDeferred
	}
	if enabled, _ := h.buildOffer(ctx, b.job()); !enabled {
		return errBuildDeferred
	}
	// Commit revocations independently of a refused deployment transaction.
	// The claim checks the same grant again under its own lock.
	allowed := false
	err := h.withSource(ctx, fn, func(_ context.Context, _ ghStep, cur *functionDoc, _ int64, _ githubapp.Repository) error {
		allowed = b.matches(cur)
		return nil
	})
	if err != nil || !allowed {
		return cmp.Or(err, errBuildDeferred)
	}
	c, err := h.buildCaller(ctx, fn)
	if err != nil {
		return err
	}
	id, host, err := h.buildRegistry(ctx, fn, c.proj)
	if err != nil || id != b.RegistryID || host != b.RegistryHost {
		return cmp.Or(err, errBuildDeferred)
	}
	spec := fn.Spec
	spec.ProjectID, spec.Image, spec.RegistryAuth = fn.ProjectID, b.digestImage(), nil
	if fn.SourceBuild.usesBuildpacks() {
		spec.Command, spec.Args = nil, nil
	}
	if err := spec.Validate(c.fs.Config()); err != nil {
		return err
	}
	if err := h.ensureFunctionNamespace(ctx, c); err != nil {
		return err
	}
	before := func(tc context.Context, dep *functionDeployment) error {
		hold := fnHold{CPUMillis: spec.CPUMillis, MemoryMi: spec.MemoryMi, Instances: spec.MaxInstances}
		if err := h.reserveFunction(tc, c, fn, hold); err != nil {
			return err
		}
		// withSource may choose not to run work; a skipped callback must abort
		// the outer claim, rather than claiming an unrelated deployment.
		bound := false
		err := h.withSource(tc, fn, func(tc context.Context, step ghStep, cur *functionDoc, _ int64, _ githubapp.Repository) error {
			if err := h.sandboxBillingGate(tc, step.project); err != nil {
				return err
			}
			reg, host, err := h.buildRegistry(tc, cur, step.project)
			if err != nil || reg != b.RegistryID || host != b.RegistryHost {
				return cmp.Or(err, errBuildDeferred)
			}
			var current buildRecord
			ok, err := h.buildStore().GetForUpdate(tc, b.ID, &current)
			if err != nil {
				return err
			}
			if !ok || !current.bindDeployment(cur, fn, dep) {
				return errBuildDeferred
			}
			if enabled, _ := h.buildOffer(tc, current.job()); !enabled {
				return errBuildDeferred
			}
			bound, err = h.buildStore().Replace(tc, b.ID, &current)
			return err
		})
		if err != nil || !bound {
			return cmp.Or(err, errBuildDeferred)
		}
		return nil
	}
	return h.startDeployment(ctx, c.fs, fn, spec.Snapshot, 0, nil, nil, before)
}

// closeDeployment calls this only for the winner of the named deployment's
// terminal state transition. Rollback and unrelated settings deploys do not
// settle any build, even if they happen to use the very same digest.
func (b *buildRecord) settle(dep *functionDeployment, state string, now time.Time) bool {
	if b.ID != dep.BuildID || b.ProjectID != dep.ProjectID || b.FunctionID != dep.FunctionID || b.Commit != dep.Commit {
		return false
	}
	outcome := map[string]functionBuildRolloutResult{depActive: functionBuildRolloutDeployed, depFailed: functionBuildRolloutFailed}[state]
	next, ok := settleFunctionBuildFromDeployment(b.transition(), dep.ID, outcome)
	if !ok {
		return false
	}
	b.State, b.EndedAt = next.State, &now
	if state == depFailed {
		b.Reason = "deployment failed"
	}
	return true
}
func (h *Handler) settleBuild(ctx context.Context, dep *functionDeployment, state string, now time.Time) error {
	var b buildRecord
	ok, err := h.buildStore().GetForUpdate(ctx, dep.BuildID, &b)
	if err != nil || !ok || !b.settle(dep, state, now) {
		return err
	}
	_, err = h.buildStore().Replace(ctx, b.ID, &b)
	return err
}
