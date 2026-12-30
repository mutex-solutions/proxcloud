package platformlife

import (
	"context"
	"time"
)

// WithVaultGrantChange serializes AppRole grant authorization and portal
// revocation with native requests, changes to the fence, and regional restore.
// Both callbacks keep the caller's project-lock context. Prepare must only
// validate current rights/policy and optionally stage an inert pending row.
// It must not issue, revoke, or activate any credential. Use must be
// idempotent and must make the portal mutation durable before returning.
// Never expose a result or credential unless the entire method succeeds.
func (j *VaultJobs) WithVaultGrantChange(ctx context.Context, id, service, location, region string, e VaultFenceEntry,
	prepare, use func(context.Context, *Installation, bool) error) error {
	if j == nil || !j.Enabled || j.continuity == nil || prepare == nil || use == nil || !e.valid() || len(e.SubjectID) != 24 ||
		e.Action != "create_login" && e.Action != "revoke_login" || service == "" || service == location {
		return ErrVaultAccessClosed
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	return j.withVaultSiteOperation(ctx, id, location, region, false,
		func(operation, locked context.Context, in *Installation, r *vaultJobRecord, rt vaultEvidenceRuntime, growth bool) error {
			if in.Status.Providers == nil || in.Status.Providers.Vault != service {
				return ErrVaultAccessClosed
			}
			if e.Action == "create_login" && !growth {
				return ErrVaultSpace
			}
			return r.runGrantChange(locked, e, func() error { return prepare(operation, in, growth) }, j.Store.saveVaultJob,
				func() error {
					return j.finishFence(locked, r, rt.Backup, e, func() error { return use(operation, in, growth) })
				})
		})
}

func (r *vaultJobRecord) runGrantChange(ctx context.Context, e VaultFenceEntry, prepare func() error,
	save func(context.Context, *vaultJobRecord) error, finish func() error) error {
	if r == nil || r.closed() || ctx.Err() != nil {
		return ErrVaultAccessClosed
	}
	if err := prepare(); err != nil {
		return err
	}
	if ctx.Err() != nil {
		return ErrVaultAccessClosed
	}
	next := *r
	next.Pending = &e
	if err := save(ctx, &next); err != nil {
		return err
	}
	*r = next
	return finish()
}
