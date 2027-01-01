package platformlife

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
)

func vaultAdmissionFixture(t *testing.T) (*Installation, *vaultJobRecord) {
	t.Helper()
	in, _, _, _ := vaultWorkloadFixture(t)
	in.ServiceID = "loc-fixed"
	in.Status.Providers = &ProviderIDs{Vault: "vault-fixed"}
	in.Status.Phase, in.Status.BOM = PhaseReady, &BOMRef{}
	now := time.Now().UTC()
	w := in.Status.Vault.Workload
	r := &vaultJobRecord{ID: in.ID, ClusterID: w.ClusterID, SealID: in.Status.Vault.SealID, Head: VaultJournalHead{Sequence: 1, SHA256: strings.Repeat("0", 64)},
		Site: &vaultSiteRecord{Location: in.ServiceID, Region: "site", WorkloadDigest: vaultWorkloadDigest(in), BreakGlassDigest: strings.Repeat("a", 64)}}
	r.LastGoodHead = r.Head
	r.LastGood = VaultSnapshot{InstallationID: r.ID, ClusterID: r.ClusterID, SealID: r.SealID, ServerVersion: "2.7.4", Voter: "bao-" + r.ID + "-0", TakenAt: now,
		Object: "snapshots/" + r.ClusterID + "/" + r.SealID + "/" + now.Format("20060102T150405Z") + "-" + strings.Repeat("0", 32) + ".snap", Version: "abc", Size: 16, SHA256: strings.Repeat("1", 64)}
	r.Site.Custody = &VaultCustodyReceipt{InstallationID: r.ID, SealID: r.SealID, Recipient: strings.Repeat("a", 40), KitSHA256: strings.Repeat("b", 64), ConfirmedAt: now}
	return in, r
}

func TestVaultAdmissionWithVerifiedPriorCopy(t *testing.T) {
	in, r := vaultAdmissionFixture(t)
	now := r.LastGood.TakenAt
	for _, tc := range []struct {
		name            string
		age             time.Duration
		attempt         bool
		failure         string
		growth, publish bool
	}{
		{"current", time.Hour, false, "", true, true},
		{"in progress", time.Hour, true, "", true, false},
		{"late", 7 * time.Hour, false, "", false, false},
		{"critical", 13 * time.Hour, false, "", false, false},
		{"failed transfer", time.Hour, false, "snapshot_failed", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			copy := *r
			at := now.Add(tc.age)
			copy.LastAttempt, copy.Attempting, copy.Failure = at, tc.attempt, tc.failure
			if !copy.accessMatches(in, "vault-fixed", in.ServiceID, "site", at) || !copy.sameReadyEvidence(r, in, in.ServiceID, "site", at) ||
				copy.backupAllowsGrowth(at) != tc.growth || copy.canPublish(at) != tc.publish {
				t.Fatal("incorrect read, growth or publication gate")
			}
		})
	}
	newer := *r
	newer.LastGood.TakenAt = now.Add(time.Hour)
	newer.LastGood.Object = strings.Replace(r.LastGood.Object, now.Format("20060102T150405Z"), newer.LastGood.TakenAt.Format("20060102T150405Z"), 1)
	newer.LastGood.Version = "later"
	if !newer.sameReadyEvidence(r, in, in.ServiceID, "site", newer.LastGood.TakenAt) || r.sameReadyEvidence(&newer, in, in.ServiceID, "site", newer.LastGood.TakenAt) {
		t.Fatal("a completed transfer may advance the receipt but never rewind it")
	}
	newer.Site.Challenge = &VaultCustodyChallenge{}
	if newer.ready(in, in.ServiceID, "site", newer.LastGood.TakenAt) {
		t.Fatal("open custody challenge accepted")
	}
}

func TestVaultProofCoversOneState(t *testing.T) {
	in, r := vaultAdmissionFixture(t)
	now := r.LastGood.TakenAt
	p := &vaultProof{in: in, record: r, at: now}
	check := func(in Installation, r vaultJobRecord, at time.Time) bool {
		return p.covers(&in, &r, in.ServiceID, "site", at)
	}
	if !check(*in, *r, now.Add(vaultProofLife-1)) || check(*in, *r, now.Add(vaultProofLife)) || (*vaultProof)(nil).covers(in, r, in.ServiceID, "site", now) {
		t.Fatal("wrong life of a proof")
	}
	head := VaultJournalHead{Sequence: 2, SHA256: strings.Repeat("2", 64)}
	for name, change := range map[string]func(*Installation, *vaultJobRecord){
		"installation revision": func(in *Installation, _ *vaultJobRecord) { in.Rev++ },
		"recorded edge": func(in *Installation, _ *vaultJobRecord) {
			v := *in.Status.Vault
			v.Native.TLSSecret = "next"
			in.Status.Vault = &v
		},
		"journal head":  func(_ *Installation, r *vaultJobRecord) { r.Head = head },
		"snapshot":      func(_ *Installation, r *vaultJobRecord) { r.LastGood.TakenAt = now.Add(time.Second) },
		"recovery case": func(_ *Installation, r *vaultJobRecord) { r.Recovery.Phase = vaultRecoveryFenced },
		"custody": func(_ *Installation, r *vaultJobRecord) {
			site, custody := *r.Site, *r.Site.Custody
			custody.KitSHA256 = strings.Repeat("c", 64)
			site.Custody = &custody
			r.Site = &site
		},
	} {
		nextIn, next := *in, *r
		change(&nextIn, &next)
		if check(nextIn, next, now.Add(2*time.Second)) {
			t.Error("proof of another state accepted:", name)
		}
	}
	// The next check reads on from the verified head, unless the snapshot's head is an older one that no check compared.
	next := *r
	next.Head = head
	if p.walked(&next) != r.Head || (*vaultProof)(nil).walked(&next) != (VaultJournalHead{}) {
		t.Fatal("wrong start of the next check")
	}
	p.record = &next
	older := next
	older.LastGoodHead.SHA256 = strings.Repeat("9", 64)
	if p.walked(r) != (VaultJournalHead{}) || p.walked(&older) != (VaultJournalHead{}) || p.walked(&next) != head {
		t.Fatal("unverified history skipped")
	}
}

func TestVaultUsageContinuity(t *testing.T) {
	in, r := vaultAdmissionFixture(t)
	now := r.LastGood.TakenAt
	digest := func(r vaultJobRecord) string {
		t.Helper()
		d, err := r.usageContinuity(in, in.ServiceID, "site", now)
		if err != nil || len(d) != 64 {
			t.Fatalf("continuity = %q, %v", d, err)
		}
		return d
	}
	first := digest(*r)
	moved := *r
	moved.Head = VaultJournalHead{Sequence: 2, SHA256: strings.Repeat("2", 64)}
	if digest(moved) != first {
		t.Fatal("a login change of another project broke the usage continuity")
	}
	moved.Recovery.Phase = vaultRecoveryFenced
	if d, err := moved.usageContinuity(in, in.ServiceID, "site", now); err == nil || d != "" {
		t.Fatal("usage continuity given during a recovery case")
	}
}

func TestVaultEvidenceBindsSiteAndSecretBlob(t *testing.T) {
	in, r := vaultAdmissionFixture(t)
	now, w, keys := r.LastGood.TakenAt, in.Status.Vault.Workload, testCertKeys(t)
	m := VaultEvidenceMaterial{EvidenceRoleID: w.NamespaceUID, EvidenceSecretID: w.ClaimUID, SnapshotRoleID: w.VolumeUID, SnapshotSecretID: w.SealSecretUID,
		Writer: S3Key{AccessKey: "fixture-write", SecretKey: "sample-only-writer"}, Reader: S3Key{AccessKey: "fixture-read", SecretKey: "sample-only-reader"}}
	custody := r.Site.Custody
	r.Site.Custody = nil
	if r.accessMatches(in, "vault-fixed", in.ServiceID, "site", now) {
		t.Fatal("backup alone accepted without custody")
	}
	r.Site.Custody = custody
	if !r.accessMatches(in, "vault-fixed", in.ServiceID, "site", now) || r.accessMatches(in, "other", in.ServiceID, "site", now) ||
		r.accessMatches(in, "vault-fixed", in.ServiceID, "site", now.Add(-time.Second)) {
		t.Fatal("site identity or receipt time not enforced")
	}
	if err := r.sealMaterial(keys, m); err != nil {
		t.Fatal(err)
	}
	if rt, err := r.openMaterial(keys); err != nil || rt != m {
		t.Fatal("sealed runtime did not open")
	}
	if !r.sameReadyEvidence(r, in, in.ServiceID, "site", now) {
		t.Fatal("unchanged valid evidence refused after operation")
	}
	if (*vaultJobRecord)(nil).sameReadyEvidence(r, in, in.ServiceID, "site", now) {
		t.Fatal("missing lock-session result accepted after operation")
	}
	changed := *r
	changed.Recovery.Phase = vaultRecoveryPosting
	if changed.sameReadyEvidence(r, in, in.ServiceID, "site", now) {
		t.Fatal("recovery fence ignored after operation")
	}
	changed = *r
	changed.Head.SHA256 = strings.Repeat("f", 64)
	if changed.sameReadyEvidence(r, in, in.ServiceID, "site", now) {
		t.Fatal("changed journal ignored after operation")
	}
	encoded, err := json.Marshal(r)
	if err != nil || strings.Contains(string(encoded), m.Reader.SecretKey) || strings.Contains(string(encoded), m.EvidenceSecretID) {
		t.Fatal("plaintext authority stored in protected evidence")
	}
	r.Site.Region = "elsewhere"
	if _, err := r.openMaterial(keys); err != ErrVaultRuntime || r.matchesSite(in) {
		t.Fatal("copied material unbound to region")
	}
}

type vaultSpaceFixture struct {
	vaultInventory
	pods  []map[string]any
	stats []kamajik8s.ClaimUse
}

func (f vaultSpaceFixture) ListPods(context.Context, string, string) ([]map[string]any, error) {
	return f.pods, nil
}

func (f vaultSpaceFixture) NodeClaims(_ context.Context, n string) ([]kamajik8s.ClaimUse, error) {
	if n != "fixture-node" {
		return nil, ErrVaultSpace
	}
	return f.stats, nil
}

func TestVaultEvidenceSpaceRequiresTheOwnedMountedDisk(t *testing.T) {
	in, _, _, inv := vaultWorkloadFixture(t)
	w := in.Status.Vault.Workload
	identity := vaultMountIdentity{namespace: FeatureVault, claim: "raft-bao-" + in.ID + "-0", handle: w.VolumeHandle,
		claimUID: w.ClaimUID, pvUID: w.VolumeUID, sizeGiB: w.SizeGiB}
	stat := kamajik8s.ClaimUse{Namespace: identity.namespace, Claim: identity.claim, Used: 3 * vaultGiB, Free: 12 * vaultGiB, At: time.Now().UTC()}
	f := vaultSpaceFixture{vaultInventory: inv, stats: []kamajik8s.ClaimUse{stat}, pods: []map[string]any{{
		"metadata": map[string]any{"namespace": "vault"}, "status": map[string]any{"phase": "Running"},
		"spec": map[string]any{"nodeName": "fixture-node", "volumes": []any{map[string]any{"persistentVolumeClaim": map[string]any{"claimName": identity.claim}}}},
	}}}
	if got, err := observeVaultMount(t.Context(), f, identity); err != nil || got != stat {
		t.Fatal("owned claim metric refused", err)
	}
	if room, err := reserveVaultStore(stat, 16*vaultGiB, 8*vaultGiB); err != nil || room.Used != stat.Used || room.WALReserve != vaultWALMinimum {
		t.Fatal("whole filesystem or WAL reserve not counted", err)
	}
	wrong := identity
	wrong.handle += "-foreign"
	if _, err := observeVaultMount(t.Context(), f, wrong); !errors.Is(err, ErrVaultSpace) {
		t.Fatal("wrong physical disk measured")
	}
	if _, err := selectedVaultClaim([]kamajik8s.ClaimUse{stat, stat}, identity, time.Now()); !errors.Is(err, ErrVaultSpace) {
		t.Fatal("ambiguous claim readings accepted")
	}
	now := stat.At
	for name, tc := range map[string]struct {
		age  time.Duration
		good bool
	}{
		"just measured":                         {0, true},
		"clock of the node is ahead":            {-10 * time.Second, true},
		"longest time between two measurements": {2*time.Minute + 3*time.Second, true},
		"one measurement missed":                {4*time.Minute + 10*time.Second, true},
		"measured no more":                      {6 * time.Minute, false},
		"clock is wrong":                        {-2 * time.Minute, false},
	} {
		stat.At = now.Add(-tc.age)
		_, err := selectedVaultClaim([]kamajik8s.ClaimUse{stat}, identity, now)
		if (err == nil) != tc.good {
			t.Errorf("%s: %v", name, err)
		}
		if err != nil && (!errors.Is(err, ErrVaultSpace) || !strings.Contains(err.Error(), identity.claim) || !strings.Contains(err.Error(), stat.At.Format(time.RFC3339))) {
			t.Errorf("%s: the refusal does not say what was read: %v", name, err)
		}
	}
}
