package platformlife

import (
	"context"
	"time"
)

// WithVaultMetadata checks the protected site record and independent recovery
// fence under regional exclusion. It is NOT a data-plane admission: no live
// health claim, login, private client or credential is made available. Only
// persisted inventory may be reported. Data calls still need WithVaultAccess.
func (j *VaultJobs) WithVaultMetadata(ctx context.Context, id, service, location, region string, read func(cluster, seal string) error) error {
	if j == nil || j.Store == nil || !j.Enabled || j.continuity == nil || read == nil {
		return ErrVaultAccessClosed
	}
	return j.Store.withVaultJob(ctx, id, func(locked context.Context, in *Installation, r *vaultJobRecord) error {
		if !r.accessMatches(in, service, location, region, time.Now().UTC()) || j.continuity.Check(locked, id, r.ClusterID, r.SealID, r.Head) != nil {
			return ErrVaultAccessClosed
		}
		if err := read(r.ClusterID, r.SealID); err != nil {
			return err
		}
		final, err := j.Store.vaultJob(locked, id)
		if err != nil || !final.sameReadyEvidence(r, in, location, region, time.Now().UTC()) || j.continuity.Check(locked, id, r.ClusterID, r.SealID, r.Head) != nil {
			return ErrVaultAccessClosed
		}
		return nil
	})
}
