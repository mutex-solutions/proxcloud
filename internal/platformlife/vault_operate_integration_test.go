//go:build integration

package platformlife

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp/armor"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
	pgp "github.com/ProtonMail/go-crypto/openpgp/v2"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// operateVoter knows exactly the logins of its first start.
type operateVoter struct {
	roles   vault.BootstrapRoles
	archive fakeSnapshot
}

func (v operateVoter) WithVaultEvidence(_ context.Context, role, secret string, use func(string) error) error {
	if (vaultAppRole{RoleID: role, SecretID: secret}) != v.roles.Evidence {
		return vault.ErrDenied
	}
	return use("evidence")
}
func (v operateVoter) WithVaultSnapshot(_ context.Context, role, secret string, use func(string) error) error {
	if (vaultAppRole{RoleID: role, SecretID: secret}) != v.roles.Snapshot {
		return vault.ErrDenied
	}
	return use("reader")
}
func (operateVoter) VerifyAudit(context.Context, string) error { return nil }
func (operateVoter) RaftServers(context.Context, string) ([]vault.RaftServer, error) {
	return nil, vault.ErrIdentity // one voter: never asked
}

func (v operateVoter) VerifyBreakGlass(_ context.Context, token, role, secret string) error {
	if token != "evidence" || (vaultAppRole{RoleID: role, SecretID: secret}) != v.roles.BreakGlass {
		return vault.ErrIdentity
	}
	return nil
}
func (operateVoter) CaptureRecoveryControl(context.Context, string, vault.RecoveryControl) (vault.RecoveryControl, error) {
	return vault.RecoveryControl{Version: 1, Ciphertext: "vault:v1:fixture"}, nil
}
func (v operateVoter) Snapshot(ctx context.Context, token string, max int64, consume func(io.Reader) error) error {
	return v.archive.Snapshot(ctx, token, max, consume)
}
func (operateVoter) RaftHealth(context.Context, string) (map[string]bool, error) {
	return nil, vault.ErrUnavailable
}
func (operateVoter) StepDown(context.Context, string) error { return vault.ErrDenied }
func (operateVoter) CloseIdleConnections()                  {}

// operateCluster has the disk of the internal store and that of the voter, each mounted by one pod.
func operateCluster(in *Installation, store string) vaultSpaceFixture {
	inv := vaultInventory{}
	f := vaultSpaceFixture{vaultInventory: inv}
	w := in.Status.Vault.Workload
	const storeUID = "40000000-0000-4000-8000-000000000001"
	for _, d := range []struct {
		namespace, claim, uid, pv, handle, size string
		free                                    int64
	}{
		{store, objectStoreInternal + "-data", storeUID, "40000000-0000-4000-8000-000000000002", "az1/pve1/local-lvm/store", "200Gi", 190 * vaultGiB},
		{FeatureVault, "raft-bao-" + in.ID + "-0", w.ClaimUID, w.VolumeUID, w.VolumeHandle, "16Gi", 14 * vaultGiB},
	} {
		name := "pvc-" + d.uid
		inv["persistentvolumeclaims/"+d.namespace+"/"+d.claim] = map[string]any{"kind": "PersistentVolumeClaim", "metadata": map[string]any{"name": d.claim, "namespace": d.namespace, "uid": d.uid},
			"spec": map[string]any{"volumeName": name}, "status": map[string]any{"phase": "Bound"}}
		inv["/v1/persistentvolumes/"+name] = map[string]any{"kind": "PersistentVolume", "metadata": map[string]any{"name": name, "uid": d.pv}, "status": map[string]any{"phase": "Bound"},
			"spec": map[string]any{"claimRef": map[string]any{"uid": d.uid, "name": d.claim, "namespace": d.namespace}, "csi": map[string]any{"driver": csiDriver, "volumeHandle": d.handle}, "capacity": map[string]any{"storage": d.size}}}
		f.stats = append(f.stats, kamajik8s.ClaimUse{Namespace: d.namespace, Claim: d.claim, Used: vaultGiB, Free: d.free, At: time.Now().UTC()})
		f.pods = append(f.pods, map[string]any{"metadata": map[string]any{"namespace": d.namespace}, "status": map[string]any{"phase": "Running"},
			"spec": map[string]any{"nodeName": "fixture-node", "volumes": []any{map[string]any{"persistentVolumeClaim": map[string]any{"claimName": d.claim}}}}})
	}
	return f
}

// From an enrolled voter to a site that may be published, with the methods
// behind the operator's routes, on one database, one store and one voter.
func TestVaultOperatorPath(t *testing.T) {
	ctx := t.Context()
	db := vaultTestDB(t)
	f := newInstallFixture(t, "")
	f.cluster = testVaultCluster
	f.until(vaultAwaitingCustody)
	in, sec := f.load()
	bom := must(Current())
	in.ServiceID, in.ProvisionedBy, in.Status.Providers = "loc-fixed", ByPortal, &ProviderIDs{ObjectStorage: "store"}
	in.Status.BOM = &BOMRef{Release: bom.Release, SHA256: bom.SHA256}
	in.Spec.Vault.SnapshotBudgetGiB = 128
	in.Spec.ObjectStore.InternalCapacityGiB = 200
	in.Spec.ObjectStore.TLS = &StoreTLS{Mode: StoreTLSUpload}
	route := must(bom.For(in.Spec).storeGateway())
	in.Status.Volumes = []Volume{{Component: objectStoreInternal, PVC: route.Internal + "/" + objectStoreInternal + "-data", Handle: "az1/pve1/local-lvm/store"}}
	s := NewStore(db, textcrypt.New("fixture-key"))
	s.Keys = f.keys
	if err := s.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.installations().InsertOne(ctx, in); err != nil {
		t.Fatal(err)
	}
	if err := s.secrets().Upsert(ctx, in.ID, sec); err != nil {
		t.Fatal(err)
	}

	anchor := anchorFixture(t)
	if err := anchor.prepareIndependentVaultAnchor(in.ID, testVaultCluster, in.Status.Vault.SealID); err != nil {
		t.Fatal(err)
	}
	bucket := &fakeJournal{snapshotStoreFake: &snapshotStoreFake{t: t, id: in.ID, seal: in.Status.Vault.SealID}, rows: map[string][]byte{}}
	store := func(in *Installation, writer, reader S3Key) (*VaultBackup, error) {
		b, err := in.VaultBackupStore(writer, reader)
		if err == nil {
			vaultBackupHTTP(b.writer).Transport, vaultBackupHTTP(b.reader).Transport = bucket, bucket
		}
		return b, err
	}
	voter := operateVoter{f.made.Roles, snapshotArchive(t, 4000, true)}
	jobs := NewVaultJobs(s, true, nil, anchor)
	var measured func(*kamajik8s.ClaimUse) // changes what the kubelet says
	jobs.evidence = func(_ context.Context, in *Installation, m VaultEvidenceMaterial) (vaultEvidenceRuntime, error) {
		b, err := store(in, m.Writer, m.Reader)
		cluster := operateCluster(in, route.Internal)
		for i := range cluster.stats {
			if measured != nil {
				measured(&cluster.stats[i])
			}
		}
		return vaultEvidenceRuntime{Client: voter, Backup: b, Roles: voter, Material: m, Workload: cluster}, err
	}
	if err := jobs.prepareSiteEvidence(ctx, in.ID, "az1", true, f.journal, jobs.evidence); err != nil {
		t.Fatal(err)
	}

	var rows []string
	lose := ""
	audit := func(_ context.Context, id, phase string) error {
		if rows = append(rows, phase); phase == lose || id != in.ID {
			return errors.New("audit store")
		}
		return nil
	}
	phase := func(want string) VaultSiteStatus {
		t.Helper()
		got, err := jobs.Status(ctx, in.ID)
		if err != nil || got.Phase != want {
			t.Fatalf("phase %q, want %q: %v", got.Phase, want, err)
		}
		return got
	}
	publish := func() error {
		return jobs.WithVaultRegistrationEvidence(ctx, in.ID, in.ServiceID, "az1", func(context.Context, *Installation) error { return nil })
	}
	stopped := func(err error, says string) {
		t.Helper()
		var stop VaultInstallStop
		if !errors.As(err, &stop) || !strings.Contains(err.Error(), says) {
			t.Fatal("wrong refusal", err)
		}
	}
	recipient := must(pgp.NewEntity("operator", "", "ops@example.invalid", &packet.Config{Algorithm: packet.PubKeyAlgoEdDSA}))
	var pub bytes.Buffer
	w := must(armor.Encode(&pub, pgp.PublicKeyType, nil))
	if recipient.Serialize(w) != nil || w.Close() != nil {
		t.Fatal("recipient key")
	}
	fingerprint := strings.ToUpper(hex.EncodeToString(recipient.PrimaryKey.Fingerprint))
	type kitText struct {
		BreakGlassRoleID, BreakGlassSecretID, Challenge string
		StaticKey                                       []byte
	}
	open := func(kit []byte) (k kitText) {
		t.Helper()
		m := must(pgp.ReadMessage(bytes.NewReader(kit), pgp.EntityList{recipient}, nil, nil))
		if err := json.Unmarshal(must(io.ReadAll(m.UnverifiedBody)), &k); err != nil {
			t.Fatal(err)
		}
		return k
	}
	issue := func(replace bool) ([]byte, error) {
		return jobs.IssueVaultCustody(ctx, in.ID, pub.Bytes(), fingerprint, replace, audit)
	}

	// Nothing may pass over the custody.
	phase(vaultAwaitingCustody)
	stopped(jobs.RunSnapshot(ctx, in.ID, true), "recovery kit")
	if publish() == nil {
		t.Fatal("published without custody")
	}
	if _, err := jobs.Export(ctx, in.ID, io.Discard, audit); err == nil {
		t.Fatal("exported without a snapshot")
	}
	if _, err := jobs.IssueVaultCustody(ctx, in.ID, pub.Bytes(), strings.Repeat("0", 40), false, audit); err == nil {
		t.Fatal("kit for an unchecked key")
	}
	for _, lose = range []string{"issue_intent", "issue_outcome"} {
		if kit, err := issue(false); err == nil || kit != nil {
			t.Fatal("a kit left without its audit row", lose)
		}
		phase(vaultAwaitingCustody)
	}
	lose, rows = "", nil
	lost := open(must(issue(false)))
	if !slices.Equal(rows, []string{"issue_intent", "issue_outcome"}) {
		t.Fatal(rows)
	}
	if got := phase(vaultAwaitingAnswer); got.Custody == nil || !strings.EqualFold(got.Custody.Recipient, fingerprint) {
		t.Fatalf("%+v", got.Custody)
	}
	_, err := issue(false)
	stopped(err, "REPLACE RECOVERY KIT "+in.ID)
	kit := open(must(issue(true)))
	if (vaultAppRole{RoleID: kit.BreakGlassRoleID, SecretID: kit.BreakGlassSecretID}) != f.made.Roles.BreakGlass || len(kit.StaticKey) != 32 {
		t.Fatal("wrong kit")
	}

	// Only the answer of the last kit, once, and only with its audit row.
	confirm := func(answer string) error {
		_, err := jobs.ConfirmVaultCustody(ctx, in.ID, answer, audit)
		return err
	}
	stopped(confirm(lost.Challenge), "not the challenge")
	kept := func() vaultAppRole {
		var m vaultBootstrap
		if err := in.openVaultCredential(s.Keys, vaultBootstrapPurpose, must(s.Secrets(ctx, in.ID)).Vault.Bootstrap, &m); err != nil || m.Roles.Recovery != f.made.Roles.Recovery {
			t.Fatal("recovery login lost", err)
		}
		return m.Roles.BreakGlass
	}
	for _, lose = range []string{"confirm_intent", "confirm_outcome"} {
		if confirm(kit.Challenge) == nil || kept() != f.made.Roles.BreakGlass {
			t.Fatal("receipt without its audit row", lose)
		}
		phase(vaultAwaitingAnswer)
	}
	lose = ""
	if err := confirm(kit.Challenge); err != nil {
		t.Fatal(err)
	}
	if kept() != (vaultAppRole{}) {
		t.Fatal("the portal kept the break-glass login")
	}
	stopped(confirm(kit.Challenge), "confirmed already")
	_, err = issue(true)
	stopped(err, "confirmed already")

	phase(vaultAwaitingSnapshot)
	if publish() == nil {
		t.Fatal("published without a snapshot")
	}
	if err := jobs.RunSnapshot(ctx, in.ID, true); err != nil {
		t.Fatal(err)
	}
	if got := phase(vaultReady); got.Backup.LastGood.IsZero() || got.Backup.Copies != 1 || got.Backup.LastGoodBytes == 0 || got.LastExport != nil {
		t.Fatalf("%+v", got.Backup)
	}
	if err := publish(); err != nil {
		t.Fatal("site cannot be published", err)
	}

	// A receipt needs the whole body and its audit row.
	export := func(dst io.Writer) (VaultExportReceipt, error) { return jobs.export(ctx, in.ID, dst, audit, store) }
	if x, err := export(interruptedExport{}); err == nil || x != (VaultExportReceipt{}) || phase(vaultReady).LastExport != nil {
		t.Fatal("receipt of an interrupted export", err)
	}
	var untouched bytes.Buffer
	lose = "export_intent"
	if _, err := export(&untouched); err == nil || untouched.Len() != 0 {
		t.Fatal("bytes left before the audit")
	}
	lose = "export_outcome"
	if _, err := export(io.Discard); err == nil || phase(vaultReady).LastExport != nil {
		t.Fatal("receipt without its audit row")
	}
	lose = ""
	var file bytes.Buffer
	receipt, err := export(&file)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(file.Bytes())
	if last := phase(vaultReady).LastExport; last == nil || last.SHA256 != receipt.SHA256 || last.SHA256 != hex.EncodeToString(sum[:]) || last.Bytes != int64(file.Len()) {
		t.Fatalf("%+v", last)
	}
	if h, err := tar.NewReader(bytes.NewReader(file.Bytes())).Next(); err != nil || !strings.HasPrefix(h.Name, "journal/") {
		t.Fatal("not the export bundle", err)
	}

	// Nothing that leaves the portal or stays in the clear has a key or a login.
	status := must(json.Marshal(phase(vaultReady)))
	record := must(json.Marshal(must(s.vaultJob(ctx, in.ID))))
	for name, text := range map[string][]byte{"status": status, "record": record, "export": file.Bytes(), "audit": []byte(strings.Join(rows, " "))} {
		for _, private := range [][]byte{kit.StaticKey, []byte(hex.EncodeToString(kit.StaticKey)), []byte(kit.Challenge), []byte(kit.BreakGlassSecretID), []byte(f.made.Roles.Evidence.SecretID), []byte(f.made.Roles.Snapshot.SecretID), []byte(f.made.Reader.SecretKey)} {
			if bytes.Contains(text, private) {
				t.Fatal("key or login in the", name)
			}
		}
	}

	// A Remove needs the Vault out of service, a snapshot from after that, its export, and the number of projects.
	runs := durablejobs.New(db)
	row := must(in.StagedVaultProvider("az1"))
	row.Status = externalservice.StatusPrivate
	if err := errors.Join(runs.Ensure(ctx), db.C("externalService").Ensure(ctx), db.C("project").Ensure(ctx), db.C("vault_bindings").Ensure(ctx)); err != nil {
		t.Fatal(err)
	}
	provider := must(db.C("externalService").InsertOne(ctx, row))
	must(db.C("project").InsertOne(ctx, pgdoc.M{"id": "p1", "name": "shop"}))
	must(db.C("vault_bindings").InsertOne(ctx, pgdoc.M{"owner": pgdoc.M{"installationId": in.ID}, "namespace": pgdoc.M{"projectId": "p1"}}))
	if ok, err := s.installations().SetByID(ctx, in.ID, pgdoc.M{"status.providers.vault": provider}, nil); err != nil || !ok {
		t.Fatal(err)
	}
	remove := func(confirm string, deleteData bool) (*Run, error) {
		return s.StartRun(ctx, runs, in.ID, RunRemove, "op", confirm, "", "", SeedBackup{}, RollRead{}, false, deleteData, nil)
	}
	refused := func(confirm, says string) *VaultRemoveRefused {
		t.Helper()
		run, err := remove(confirm, true)
		var why *VaultRemoveRefused
		if run != nil || !errors.As(err, &why) || !errors.Is(err, ErrVaultPreserved) || !strings.Contains(err.Error(), says) || !slices.Equal(why.Projects, []string{"shop (p1)"}) {
			t.Fatal("wrong refusal", err)
		}
		return why
	}
	var gate VaultGate
	growth := func() (grows bool) {
		t.Helper()
		if err := jobs.WithVaultAccess(ctx, in.ID, provider, in.ServiceID, "az1", func(c context.Context, _ *Installation, g bool) error {
			grows, gate = g, VaultGateOf(c)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if grows != (gate == VaultGate{}) {
			t.Fatal("growth and its gate differ", grows, gate)
		}
		return grows
	}
	phase(vaultPublished)
	refused("", "vault/withdraw")
	// The phrase of a lost platform asks for no export. It still needs the approval to delete the data.
	refused("remove "+in.Name, LostPlatformConfirm(in.Name))
	{
		was := must(s.Get(ctx, in.ID))
		if _, err := remove(LostPlatformConfirm(in.Name), false); !errors.Is(err, ErrVaultPreserved) {
			t.Fatal("no approval", err)
		}
		run, err := remove(LostPlatformConfirm(in.Name), true)
		if err != nil || !run.LostPlatform || !run.Confirmed {
			t.Fatal("a lost platform waits for an export", err)
		}
		_, gone := s.runs().DeleteByID(ctx, run.ID)
		_, back := s.installations().Replace(ctx, in.ID, was)
		if err := errors.Join(gone, back); err != nil {
			t.Fatal(err)
		}
	}
	if !growth() {
		t.Fatal("the site has no room before the test", gate)
	}
	// An enable and a first write some seconds later read the same two volumes at another point of the kubelet's interval.
	for name, age := range map[string]time.Duration{"old measurement": 2*time.Minute + 3*time.Second, "node clock ahead": -10 * time.Second} {
		measured = func(c *kamajik8s.ClaimUse) { c.At = c.At.Add(-age) }
		if !growth() {
			t.Error("a healthy site takes no data:", name, gate)
		}
	}
	for name, change := range map[string]func(*kamajik8s.ClaimUse){
		vaultGateStoreRoom: func(c *kamajik8s.ClaimUse) {
			if c.Namespace == route.Internal {
				c.Free, c.Used = 20*vaultGiB, 180*vaultGiB
			}
		},
		vaultGateRaftRoom: func(c *kamajik8s.ClaimUse) {
			if c.Namespace == FeatureVault {
				c.At = c.At.Add(-time.Hour)
			}
		},
	} {
		measured = change
		if growth() || gate.Name != name || gate.Read == "" {
			t.Error("wrong gate", name, gate)
		}
		if got := phase(vaultPublished); got.NoNewData == nil || got.NoNewData.Name != name || !strings.Contains(got.Next, gate.Read) {
			t.Errorf("the status does not show %s: %+v", name, got)
		}
	}
	measured = nil
	if !growth() || phase(vaultPublished).NoNewData != nil {
		t.Error("the refusal stays after there is room again", gate)
	}
	stopped(jobs.WithdrawVault(ctx, in.ID, in.Rev+1, audit), "has changed")
	lose = "withdraw_outcome"
	if jobs.WithdrawVault(ctx, in.ID, in.Rev, audit) == nil || !growth() {
		t.Fatal("withdrawn without its audit row")
	}
	lose = ""
	var since time.Time
	for range 2 {
		if err := jobs.WithdrawVault(ctx, in.ID, in.Rev, audit); err != nil {
			t.Fatal(err)
		}
		at := must(s.vaultWithdrawn(ctx, must(s.Get(ctx, in.ID))))
		if at.IsZero() || !since.IsZero() && at != since {
			t.Fatal("no time, or a repeat moved it", at)
		}
		since = at
	}
	if growth() || gate.Name != vaultGateWithdrawn {
		t.Fatal("a request can still write after the withdrawal", gate)
	}
	refused("", "vault/snapshot")
	*bucket.snapshotStoreFake = snapshotStoreFake{t: t, id: in.ID, seal: in.Status.Vault.SealID} // it keeps one object
	if err := jobs.RunSnapshot(ctx, in.ID, true); err != nil {
		t.Fatal(err)
	}
	if got := phase(vaultOutOfService); !strings.Contains(got.Next, "vault/export") || !strings.Contains(got.Next, "vault/publish") {
		t.Fatal(got.Next)
	}
	refused("", "vault/export")
	if _, err := export(io.Discard); err != nil {
		t.Fatal(err)
	}
	if _, err := remove("", false); !errors.Is(err, ErrVaultPreserved) || !errors.Is(err, ErrObjectStorePreserved) {
		t.Fatal("no approval", err)
	}
	why := refused("remove "+in.Name, "deleteData")
	if why.Confirm != "remove "+in.Name+" with the Vault of 1 project" || !strings.Contains(phase(vaultOutOfService).Next, why.Confirm) {
		t.Fatal(why.Confirm)
	}
	run, err := remove(why.Confirm, true)
	if err != nil || !run.DeleteData || run.Confirmed {
		t.Fatal("an exported Vault still holds the Remove, or the phrase gave up the lost cluster", err)
	}
	if err := jobs.RunSnapshot(ctx, in.ID, true); err != ErrVaultBusy {
		t.Fatal("a snapshot during the Remove", err)
	}
}
