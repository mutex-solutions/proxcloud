package platformlife

import (
	"context"
	"time"
)

// WithVaultMetadata checks the protected site record and independent recovery
// fence under shared regional admission. It is NOT a data-plane admission: no live
// health claim, login, private client or credential is made available. Only
// persisted inventory may be reported. Data calls still need WithVaultAccess.
func (j *VaultJobs) WithVaultMetadata(ctx context.Context, id, service, location, region string, read func(cluster, seal string) error) error {
	if j == nil || j.Store == nil || !j.Enabled || j.anchor() == nil || read == nil {
		return ErrVaultAccessClosed
	}
	return j.Store.withVaultJob(ctx, id, vaultAdmission, func(locked context.Context, in *Installation, r *vaultJobRecord) error {
		now := time.Now().UTC()
		if !r.accessMatches(in, service, location, region, now) {
			return vaultRefused(id, "record", r.recordState(in, now))
		}
		if !j.anchored(locked, r) {
			return vaultRefused(id, "continuity", "the continuity storage does not confirm the head of the journal")
		}
		if err := read(r.ClusterID, r.SealID); err != nil {
			return err
		}
		return j.checkVaultResult(locked, in, r, location, region, vaultAdmission)
	})
}
