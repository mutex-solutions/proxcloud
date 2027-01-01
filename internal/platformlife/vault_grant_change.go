package platformlife

import (
	"context"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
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
	if j == nil || !j.Enabled || j.anchor() == nil || prepare == nil || use == nil ||
		!(e.loginChange() || e.forgetChange()) || service == "" || service == location {
		return ErrVaultAccessClosed
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	return j.withVaultSiteOperation(ctx, id, location, region, vaultMutation,
		func(locked context.Context, in *Installation, r *vaultJobRecord, rt vaultEvidenceRuntime, growth bool) error {
			if in.Status.Providers == nil || in.Status.Providers.Vault != service {
				return vaultRefused(id, "provider", "the installation has another provider, or none")
			}
			if e.Action == "create_login" && !growth {
				gate := VaultGateOf(locked)
				logVaultGate(id, gate.Name, gate.Read)
				return vault.ErrNoNewData
			}
			return r.runGrantChange(locked, e, func() error { return prepare(locked, in, growth) }, j.Store.saveVaultJob,
				func() error {
					return j.finishFence(locked, r, rt.Backup, e, func() error { return use(locked, in, growth) })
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

// The deletion of a namespace ends every login in it. Its subject is the
// generation in the namespace path, which is never used again.
func (e VaultFenceEntry) loginChange() bool {
	return (e.Action == "create_login" || e.Action == "revoke_login" || e.Action == "delete_namespace") && len(e.SubjectID) == 24 && e.valid()
}

func (e VaultFenceEntry) forgetChange() bool {
	return e.Action == "forget_item" && len(e.SubjectID) == 24 && e.valid()
}

func (j *VaultJobs) pendingEffect(e VaultFenceEntry) func(context.Context, *Installation, string, VaultFenceEntry) error {
	switch {
	case e.loginChange():
		return j.BlockGrant
	case e.forgetChange():
		return j.ForgetItem
	default:
		return nil
	}
}

// A pending change prevents ordinary admission, including snapshots. Only the
// saved intent may advance: block a login, finish forgetting the same item, or
// record that a namespace whose removal was confirmed may be deleted.
func (j *VaultJobs) resumeGrant(ctx context.Context, saved *vaultJobRecord) error {
	if j.anchor() == nil || saved.Pending == nil {
		return ErrVaultAccessClosed
	}
	e := *saved.Pending
	apply := j.pendingEffect(e)
	if apply == nil {
		return ErrVaultAccessClosed
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	return j.Store.withVaultJob(ctx, saved.ID, vaultMutation, func(locked context.Context, in *Installation, r *vaultJobRecord) error {
		if !r.matchesSite(in) || !r.Head.valid() || r.Head != saved.Head || r.ClusterID != saved.ClusterID || r.SealID != saved.SealID ||
			r.Pending == nil || *r.Pending != e || r.Recovery.Phase != "" || r.busy(time.Now()) || in.Status.Providers == nil || in.Status.Providers.Vault == "" {
			return ErrVaultAccessClosed
		}
		rt, err := j.openVaultEvidence(locked, in, r)
		if err != nil {
			return ErrVaultAccessClosed
		}
		defer rt.close()
		if !rt.Backup.boundTo(r.ID, r.SealID) || rt.verifyAudit(locked) != nil {
			return ErrVaultAccessClosed
		}
		return j.finishFence(locked, r, rt.Backup, e, func() error {
			return apply(locked, in, r.Site.Region, e)
		})
	})
}
