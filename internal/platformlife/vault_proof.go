package platformlife

import (
	"context"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
)

const (
	vaultProofLife    = 30 * time.Second
	vaultProofRefresh = vaultProofLife / 2
)

// vaultProof is one complete live check of a site, kept in memory for ordinary
// reads. It counts for the same installation revision, journal head, snapshot
// and custody only, and never replaces the checks of the protected record.
type vaultProof struct {
	in         *Installation
	record     *vaultJobRecord
	client     *vault.Client // checked: disk, mounts, version and cluster
	native     bool
	full       *VaultGate // nil: there is room for new data
	at         time.Time  // before the check started
	refreshing bool       // under VaultJobs.proofMu
}

func (p *vaultProof) covers(in *Installation, r *vaultJobRecord, location, region string, now time.Time) bool {
	return p != nil && now.Sub(p.at) < vaultProofLife && p.identifies(in) &&
		r.sameReadyEvidence(p.record, in, location, region, now) && r.LastGood == p.record.LastGood
}

func (p *vaultProof) identifies(in *Installation) bool {
	return p != nil && in != nil && in.Status.Vault != nil && in.ID == p.in.ID && in.Rev == p.in.Rev && *in.Status.Vault == *p.in.Status.Vault
}

// walked is the head up to which an earlier proof verified this journal, zero
// if the whole journal must be read again. Every snapshot still reads it all.
func (p *vaultProof) walked(r *vaultJobRecord) VaultJournalHead {
	if p == nil || p.record.ClusterID != r.ClusterID || p.record.SealID != r.SealID || p.record.Head.Sequence > r.Head.Sequence ||
		p.record.LastGoodHead != r.LastGoodHead && r.LastGoodHead.Sequence < p.record.Head.Sequence {
		return VaultJournalHead{}
	}
	return p.record.Head
}

type vaultProofKey struct{}

// Only WithVaultRead puts a proof into a context, for the duration of one read.
func vaultProofOf(ctx context.Context, in *Installation) *vaultProof {
	if p, _ := ctx.Value(vaultProofKey{}).(*vaultProof); p.identifies(in) {
		return p
	}
	return nil
}

func (j *VaultJobs) vaultProof(id string) *vaultProof {
	j.proofMu.Lock()
	defer j.proofMu.Unlock()
	return j.proofs[id]
}

func (j *VaultJobs) setVaultProof(id string, p *vaultProof) {
	j.proofMu.Lock()
	old := j.proofs[id]
	if j.proofs == nil {
		j.proofs = map[string]*vaultProof{}
	}
	if j.proofs[id] = p; p == nil {
		delete(j.proofs, id)
	}
	j.proofMu.Unlock()
	if old != nil && old.client != nil {
		old.client.CloseIdleConnections() // a read in flight keeps its connection
	}
}

// WithVaultRead is WithVaultAccess for a request that changes nothing on the
// site or in the project's inventory. Reads share the site lock and one live
// proof; each reads the protected record and the independent anchor before and
// after its call, so a recovery case, a moved head or a lost lock session
// still suppresses its result.
func (j *VaultJobs) WithVaultRead(ctx context.Context, id, service, location, region string, use func(context.Context, *Installation, bool) error) error {
	if j == nil || j.Store == nil || !j.Enabled || j.anchor() == nil || use == nil {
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
		p := j.vaultProof(id)
		if !p.covers(in, r, location, region, now) {
			// ponytail: concurrent first reads each run the check, at most one
			// per lock session. Share one check if that ever matters.
			var err error
			if p, err = j.proveVaultSite(locked, in, r, location, region, p); err != nil {
				return err
			}
		} else if now.Sub(p.at) >= vaultProofRefresh {
			j.refreshVaultProof(p, location, region)
		}
		if err := use(context.WithValue(locked, vaultProofKey{}, p), in, p.full == nil && r.backupAllowsGrowth(now)); err != nil {
			return err
		}
		return j.checkVaultResult(locked, in, r, location, region, vaultAdmission)
	})
}

func (j *VaultJobs) proveVaultSite(ctx context.Context, in *Installation, r *vaultJobRecord, location, region string, old *vaultProof) (*vaultProof, error) {
	p := &vaultProof{in: in, record: r, at: time.Now()}
	check, cancel := context.WithTimeout(ctx, vaultProofLife)
	defer cancel()
	rt, current, err := j.checkVaultSite(check, in, r, location, region, old.walked(r))
	if err == nil {
		// Both are the real clients; only a test hands in others.
		p.client, _ = rt.Client.(*vault.Client)
		edge, _ := rt.Workload.(nativeInventory)
		p.native = edge != nil && verifyNativeEdge(check, in, edge) == nil
		p.full = observeVaultGrowth(check, in, rt.Workload, current.LastGood.Size)
		rt.Backup.closeIdleConnections()
		if check.Err() != nil {
			rt.Client.CloseIdleConnections()
			err = vaultRefused(in.ID, "check_time", "the checks of the site took longer than 30 seconds, or the request ended")
		}
	}
	if err != nil {
		if ctx.Err() == nil { // the site failed, not a caller that went away
			j.setVaultProof(in.ID, nil)
		}
		return nil, err
	}
	j.noteVaultRoom(in.ID, p.full)
	j.setVaultProof(in.ID, p)
	return p, nil
}

// refreshVaultProof replaces a proof in use before it ends, once. A failed
// check withdraws it; if none could run, it ends at its time. Either way the
// next read checks the site itself.
func (j *VaultJobs) refreshVaultProof(p *vaultProof, location, region string) {
	j.proofMu.Lock()
	started := p.refreshing
	p.refreshing = true
	j.proofMu.Unlock()
	if started {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_ = j.Store.withVaultJob(ctx, p.in.ID, vaultAdmission, func(locked context.Context, in *Installation, r *vaultJobRecord) error {
			if !r.ready(in, location, region, time.Now().UTC()) {
				return ErrVaultAccessClosed
			}
			_, err := j.proveVaultSite(locked, in, r, location, region, p)
			return err
		})
	}()
}
