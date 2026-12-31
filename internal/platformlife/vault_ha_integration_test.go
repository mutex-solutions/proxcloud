//go:build integration

package platformlife

import (
	"context"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// The restart behind the operator's route: only on a settled site, only after a
// snapshot, and the chart is recorded once the last voter runs it.
func TestVaultRestartVotersOnRecords(t *testing.T) {
	ctx, db := t.Context(), vaultTestDB(t)
	bom, current := vaultBOM(t), Current
	Current = func() (Embedded, error) { return Embedded{SHA256: strings.Repeat("b", 64), BOM: bom}, nil }
	t.Cleanup(func() { Current = current })

	in, sec, keys, _ := haWorkloadFixture(t)
	now, chart := time.Now().UTC(), bom.Feature(FeatureVault).Chart
	in.ServiceID, in.ProvisionedBy, in.Status.Phase = "loc-fixed", ByPortal, PhaseReady
	in.Status.BOM, in.Status.Vault.Onboarding.Phase = &BOMRef{Release: bom.Release, SHA256: strings.Repeat("b", 64)}, vaultAwaitingCustody
	in.Status.Components = []ComponentStatus{{Name: FeatureVault, Cluster: ClusterWorkload, Version: "0.0.9", Digest: "sha256:" + strings.Repeat("9", 64), Managed: true}}
	names, head := in.vaultNames(), VaultJournalHead{Sequence: 1, SHA256: strings.Repeat("0", 64)}
	r := &vaultJobRecord{ID: in.ID, ClusterID: in.Status.Vault.Workload.ClusterID, SealID: in.Status.Vault.SealID, Head: head, LastGoodHead: head,
		Site: &vaultSiteRecord{Location: in.ServiceID, Region: "site", WorkloadDigest: vaultWorkloadDigest(in), BreakGlassDigest: strings.Repeat("a", 64)}}
	snapshot := func(at time.Time) VaultSnapshot {
		return VaultSnapshot{InstallationID: r.ID, ClusterID: r.ClusterID, SealID: r.SealID, ServerVersion: "2.7.4", Voter: names.pod(0), Voters: names.haPods(), TakenAt: at,
			Object: "snapshots/" + r.ClusterID + "/" + r.SealID + "/" + at.Format("20060102T150405Z") + "-" + strings.Repeat("0", 32) + ".snap", Version: "abc", Size: 16, SHA256: strings.Repeat("1", 64)}
	}
	r.LastGood = snapshot(now.Add(-2 * time.Hour))
	r.Site.Custody = &VaultCustodyReceipt{InstallationID: r.ID, SealID: r.SealID, Recipient: strings.Repeat("a", 40), KitSHA256: strings.Repeat("b", 64), ConfirmedAt: now.Add(-3 * time.Hour)}
	writer, reader := must(newS3Key("")), must(newS3Key(""))
	if err := r.sealMaterial(keys, VaultEvidenceMaterial{memberUID(4, 1), memberUID(4, 2), memberUID(4, 3), memberUID(4, 4), *writer, *reader}); err != nil {
		t.Fatal(err)
	}
	s := NewStore(db, textcrypt.New("fixture-key"))
	s.Keys = keys
	if err := s.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	must(s.installations().InsertOne(ctx, in))
	must(s.vaultJobs().InsertOne(ctx, r))
	if err := s.secrets().Upsert(ctx, in.ID, sec); err != nil {
		t.Fatal(err)
	}
	f := newHARestart(t, in, 1)
	backup, _ := testVaultBackup(t, "")
	stored := false // whether the bucket still has the recorded copy
	backup.id = in.ID
	vaultBackupHTTP(backup.reader).Transport = storeRoundTrip(func(req *http.Request) (*http.Response, error) {
		resp := &http.Response{StatusCode: 404, Header: http.Header{}, Body: http.NoBody, Request: req}
		if m := r.LastGood; stored && req.Method == "GET" && req.URL.Path == "/"+vaultBucket(in.ID)+"/"+m.Object && req.URL.Query().Get("versionId") == m.Version {
			resp.StatusCode, resp.Body = 200, io.NopCloser(strings.NewReader(strings.Repeat("x", int(m.Size))))
			resp.Header.Set("X-Amz-Version-Id", m.Version)
			resp.Header.Set("Content-Length", strconv.FormatInt(m.Size, 10))
		}
		return resp, nil
	})
	jobs := NewVaultJobs(s, true, nil, nil)
	jobs.evidence = func(context.Context, *Installation, VaultEvidenceMaterial) (vaultEvidenceRuntime, error) {
		rt := f.runtime()
		rt.Backup = backup
		return rt, nil
	}
	row := func() ComponentStatus { return must(s.Get(ctx, in.ID)).Status.Components[0] }

	// The snapshot is old, and a new one is refused without the continuity storage.
	if _, err := jobs.RestartVoters(ctx, in.ID); err == nil || len(f.changes) != 0 {
		t.Fatal("restarted without a snapshot", err, f.changes)
	}
	r.LastGood = snapshot(now.Add(-time.Minute))
	if err := s.saveVaultJob(ctx, r); err != nil {
		t.Fatal(err)
	}
	// A recent receipt whose copy is gone is no way back either.
	if _, err := jobs.RestartVoters(ctx, in.ID); err == nil || len(f.changes) != 0 {
		t.Fatal("restarted on a receipt without its copy", err, f.changes)
	}
	stored = true
	if p, err := jobs.RestartVoters(ctx, in.ID); err != nil || p.Phase != vaultRestarting || p.Waiting == "" || !slices.Equal(f.changes, []string{"restart 1"}) || row().Version != "0.0.9" {
		t.Fatal("did not begin", p, err, f.changes)
	}
	f.settle()
	if voters, err := jobs.Voters(ctx, in.ID); err != nil || len(voters) != 3 || !voters[0].Leader || voters[1].Host != "pve2" || voters[2].Machine != "machine-2" {
		t.Fatal(voters, err)
	}
	if p, err := jobs.RestartVoters(ctx, in.ID); err != nil || p != (VaultInstallProgress{Phase: vaultRestarted}) || row().Version != chart.Version || row().Digest != chart.Digest || len(f.changes) != 1 {
		t.Fatal("chart not recorded", p, err, row())
	}
	if err := must(s.Get(ctx, in.ID)).vaultHeld(); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.installations().SetByID(ctx, in.ID, map[string]any{"status.phase": PhaseFailed}, nil); err != nil || !ok {
		t.Fatal(err)
	}
	if _, err := jobs.RestartVoters(ctx, in.ID); VaultRefusal(err, nil) == nil {
		t.Fatal("restarted on a platform whose run failed", err)
	}
}
