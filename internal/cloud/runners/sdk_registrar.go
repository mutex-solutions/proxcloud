package runners

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/actions/scaleset"
	"github.com/mutex-solutions/proxcloud/internal/githubapp"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// RegistrarScope is resolved from the stored runners-purpose grant per call.
// Verify must recheck that grant and the exact durable VM intent after remote
// reads. Status reads organization detail for a verified SDK identity only.
type RegistrarScope struct {
	Client    *scaleset.Client
	Admission Admission
	Verify    func(context.Context) error
	Status    func(context.Context, int64, string) (githubapp.RunnerStatus, error)
}

type registrationSDK interface {
	GetRunnerScaleSetByID(context.Context, int) (*scaleset.RunnerScaleSet, error)
	GetRunnerByName(context.Context, string) (*scaleset.RunnerReference, error)
	GetRunner(context.Context, int) (*scaleset.RunnerReference, error)
	GenerateJitRunnerConfig(context.Context, *scaleset.RunnerScaleSetJitRunnerSetting, int) (*scaleset.RunnerScaleSetJitRunnerConfig, error)
	RemoveRunner(context.Context, int64) error
}

type sdkRegistrar struct {
	resolve func(context.Context, Pool, VM) (RegistrarScope, registrationSDK, error)
}

// NewSDKRegistrar does not retain SDK clients or credentials between calls.
// ReconcileRuntime owns the VM lease and commits each intent exactly once;
// neither an interrupted mint nor an ambiguous removal is an invitation to retry.
func NewSDKRegistrar(resolve func(context.Context, Pool, VM) (RegistrarScope, error)) RunnerRegistrar {
	return sdkRegistrar{resolve: func(ctx context.Context, p Pool, v VM) (RegistrarScope, registrationSDK, error) {
		if resolve == nil {
			return RegistrarScope{}, nil, ErrBlocked
		}
		scope, err := resolve(ctx, p, v)
		if err != nil || scope.Client == nil {
			return RegistrarScope{}, nil, ErrBlocked
		}
		return scope, scope.Client, nil
	}}
}

type registrationCall struct {
	RegistrarScope
	sdk  registrationSDK
	pool Pool
	vm   VM
}

// A caller may have set a retry policy on its context. Never inherit it: only
// the exchange of a new registration token is repeated, never the operation,
// including on a lost response or a rate-limited write.
func registrationContext(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	return scaleset.WithRequestRetry(ctx, githubapp.RunnerSDKRetry), cancel
}

func (r sdkRegistrar) open(ctx context.Context, p Pool, v VM) (registrationCall, error) {
	if err := ctx.Err(); err != nil {
		return registrationCall{}, err
	}
	if pgdoc.RejectInheritedTransaction(ctx) != nil || r.resolve == nil || p.Validate() != nil || p.ID == "" || p.SetCreatePending ||
		!validSDKID(p.ScaleSetID) || !validSDKID(p.Binding.GroupID) || p.Binding.GrantRevision == "" || (p.State != Active && p.State != Draining) {
		return registrationCall{}, ErrBlocked
	}
	if v.ID == "" || v.PoolID != p.ID || v.Placement.ServiceID != p.ServiceID || v.VMID < 100 || !v.Prepared ||
		!v.Attachment.Valid(v.ID, v.Cluster, v.UUID) || v.RunnerName != "pc-runner-"+v.ID || !label.MatchString(v.RunnerName) ||
		(v.State != Starting && v.State != Idle && v.State != Busy && v.State != Removing) ||
		(v.Runtime != MintIntent && v.Runtime != HandoffIntent && v.Runtime != Registered) ||
		(v.RunnerID == 0 && v.Runtime != MintIntent) || (v.RunnerID != 0 && !validSDKID(v.RunnerID)) {
		return registrationCall{}, ErrBlocked
	}
	scope, sdk, err := r.resolve(ctx, p, v)
	if ctx.Err() != nil {
		return registrationCall{}, ctx.Err()
	}
	if err != nil || sdk == nil || scope.Verify == nil || scope.Status == nil {
		return registrationCall{}, ErrBlocked
	}
	a := scope.Admission
	removal := p.State == Draining || v.State == Removing // Mint accepts neither
	if (!a.VMQualified && !removal) || a.ScaleSetID != p.ScaleSetID || !p.Binding.refreshedBy(a.Binding, p.ProjectID, p.Config, time.Now()) {
		return registrationCall{}, ErrBlocked
	}
	set, err := sdk.GetRunnerScaleSetByID(ctx, int(p.ScaleSetID))
	if ctx.Err() != nil {
		return registrationCall{}, ctx.Err()
	}
	if err != nil {
		return registrationCall{}, githubapp.RunnerSDKError(err)
	}
	if !(ScaleSet{pool: p}).matches(set, p.ScaleSetID) || (!removal && set.RunnerGroupName != "" && set.RunnerGroupName != p.Group) {
		return registrationCall{}, ErrBlocked
	}
	return registrationCall{scope, sdk, p, v}, nil
}

func (c registrationCall) fence(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := c.Verify(ctx); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return ErrBlocked
	}
	if !c.Admission.Binding.valid(c.pool.ProjectID, c.pool.Config, time.Now()) {
		return ErrBlocked
	}
	return ctx.Err()
}

func (c registrationCall) matches(ref *scaleset.RunnerReference) bool {
	return ref != nil && ref.ID > 0 && ref.Name == c.vm.RunnerName && int64(ref.RunnerScaleSetID) == c.pool.ScaleSetID && (c.vm.RunnerID == 0 || int64(ref.ID) == c.vm.RunnerID)
}

// SDK v0.5.0 indexes the first item when the server claims a count of
// one; a malformed list must not crash a worker or count as absence.
func (c registrationCall) byName(ctx context.Context) (ref *scaleset.RunnerReference, err error) {
	defer func() {
		if recover() != nil {
			ref = nil
			err = ErrVMPending
		}
	}()
	ref, err = c.sdk.GetRunnerByName(ctx, c.vm.RunnerName)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return ref, githubapp.RunnerSDKError(err)
}

func (r sdkRegistrar) Mint(ctx context.Context, p Pool, v VM) (JIT, error) {
	ctx, cancel := registrationContext(ctx)
	defer cancel()
	if p.State != Active || v.State != Starting || v.Runtime != MintIntent || v.RunnerID != 0 || v.RemoveIntent || v.Job != nil || !time.Now().Before(v.Deadline) {
		return JIT{}, ErrBlocked
	}
	c, err := r.open(ctx, p, v)
	if err != nil {
		return JIT{}, err
	}
	ref, err := c.byName(ctx)
	if err != nil {
		return JIT{}, err
	}
	// Never replace or adopt by name on mint. ErrConflict means we have
	// positively observed a collision before issuing the write.
	if ref != nil {
		return JIT{}, ErrConflict
	}
	if err := c.fence(ctx); err != nil {
		return JIT{}, err
	}
	if !time.Now().Before(v.Deadline) {
		return JIT{}, ErrBlocked
	}
	out, err := c.sdk.GenerateJitRunnerConfig(ctx, &scaleset.RunnerScaleSetJitRunnerSetting{Name: v.RunnerName, WorkFolder: "_work"}, int(p.ScaleSetID))
	if ctx.Err() != nil {
		return JIT{}, ctx.Err()
	}
	if err != nil {
		return JIT{}, githubapp.RunnerSDKError(err)
	}
	if out == nil || !c.matches(out.Runner) || out.EncodedJITConfig == "" || len(out.EncodedJITConfig) > 45000 ||
		strings.ContainsAny(out.EncodedJITConfig, "\r\n\x00 \t") || out.EncodedJITConfig == "pc-smoke-only-v1" {
		return JIT{}, ErrVMPending
	}
	if err := c.fence(ctx); err != nil {
		return JIT{}, err
	}
	if !time.Now().Before(v.Deadline) {
		return JIT{}, ErrVMPending
	}
	return JIT{ID: int64(out.Runner.ID), Name: v.RunnerName, Encoded: out.EncodedJITConfig}, nil
}

// Observe both indexes. A known ID also needs a runner-specific not-found
// before reporting absence. For an unhanded mint without an ID, a successful
// empty exact-name lookup is sufficient. A bare HTTP 404 is not proof.
func (c registrationCall) observe(ctx context.Context) (Registration, error) {
	named, err := c.byName(ctx)
	if err != nil {
		return Registration{}, err
	}
	if named != nil && !c.matches(named) {
		return Registration{}, ErrConflict
	}
	id := c.vm.RunnerID
	if id == 0 {
		if named == nil {
			if c.vm.unhandedMint() && !c.vm.RemoveIntent {
				return Registration{Absent: true}, nil
			}
			return Registration{}, ErrVMPending
		}
		id = int64(named.ID)
	}
	ref, err := c.sdk.GetRunner(ctx, int(id))
	if ctx.Err() != nil {
		return Registration{}, ctx.Err()
	}
	if err != nil {
		var limited *scaleset.RateLimitError
		if named == nil && ref == nil && errors.Is(err, scaleset.RunnerNotFoundError) && errors.Is(err, scaleset.NotFoundError) &&
			!errors.Is(err, scaleset.UnauthorizedError) && !errors.As(err, &limited) {
			return Registration{Absent: true}, nil
		}
		return Registration{}, githubapp.RunnerSDKError(err)
	}
	if named == nil || !c.matches(ref) || *ref != *named {
		return Registration{}, ErrConflict
	}
	result := Registration{ID: id, Name: ref.Name}
	status, err := c.Status(ctx, id, ref.Name)
	if ctx.Err() != nil {
		return Registration{}, ctx.Err()
	}
	if err != nil {
		return Registration{}, ErrVMPending
	}
	result.StatusKnown = true
	result.Online = status.Online
	result.Busy = status.Busy
	return result, nil
}

func (r sdkRegistrar) Observed(ctx context.Context, p Pool, v VM) (Registration, error) {
	ctx, cancel := registrationContext(ctx)
	defer cancel()
	c, err := r.open(ctx, p, v)
	if err != nil {
		return Registration{}, err
	}
	result, err := c.observe(ctx)
	if err != nil {
		return Registration{}, err
	}
	if err := c.fence(ctx); err != nil {
		return Registration{}, err
	}
	return result, nil
}

func (r sdkRegistrar) Remove(ctx context.Context, p Pool, v VM) error {
	ctx, cancel := registrationContext(ctx)
	defer cancel()
	if !v.RemoveIntent || !validSDKID(v.RunnerID) || (v.Runtime == MintIntent && !v.unhandedMint()) || (v.State != Removing && v.State != Idle) ||
		(v.State == Idle && (v.Job != nil || v.Runtime != Registered)) ||
		(v.State == Idle && p.State != Draining && v.RetireReason != IdleSurplus && (v.ReservedAt.IsZero() || time.Now().Before(v.ReservedAt.Add(IdleLife)))) {
		return ErrBlocked
	}
	c, err := r.open(ctx, p, v)
	if err != nil {
		return err
	}
	result, err := c.observe(ctx)
	if err != nil {
		return err
	}
	if !registrationMatches(v, result) || !result.StatusKnown || result.Busy || (v.unhandedMint() && result.Online) {
		return ErrConflict
	}
	if err := c.fence(ctx); err != nil {
		return err
	}
	err = c.sdk.RemoveRunner(ctx, v.RunnerID)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return githubapp.RunnerSDKError(err) // absence is established by a later observation
}
