package platformlife

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

const (
	emptyVoterCluster = "00000000-0000-4000-8000-0000000000ee"
	secondCase        = "bb222222-2222-4222-a222-222222222222"
	kitAnswer         = "0123456789abcdef0123456789abcdef"
)

// memoryStore is the backup bucket: whole objects by key, one version each.
type memoryStore map[string][]byte

func (m memoryStore) RoundTrip(r *http.Request) (*http.Response, error) {
	resp := &http.Response{StatusCode: 200, Request: r, Header: http.Header{"X-Amz-Version-Id": {"v1"}}}
	var body []byte
	switch r.Method {
	case "PUT":
		m[r.URL.Path] = must(io.ReadAll(r.Body))
	case "GET":
		if body = m[r.URL.Path]; body == nil {
			resp.StatusCode, body = 404, []byte(`<Error><Code>NoSuchKey</Code></Error>`)
		}
	}
	resp.ContentLength, resp.Body = int64(len(body)), io.NopCloser(bytes.NewReader(body))
	resp.Header.Set("Content-Length", strconv.Itoa(len(body)))
	return resp, nil
}

// emptyStore is an object store without the backup bucket.
type emptyStore struct{}

func (emptyStore) RoundTrip(r *http.Request) (*http.Response, error) {
	body := `<Error><Code>NoSuchBucket</Code></Error>`
	return &http.Response{StatusCode: 404, Request: r, Header: http.Header{}, ContentLength: int64(len(body)), Body: io.NopCloser(strings.NewReader(body))}, nil
}

// recoveryFixture is the site of installFixture with an enrolled Vault, one
// verified snapshot and an open recovery case. The voter's state goes by claim.
type recoveryFixture struct {
	*installFixture
	job      []byte // committed
	anchor   *FileVaultContinuity
	store    memoryStore
	original string
	old      vault.BootstrapRoles
	voters   map[string]string // claim -> cluster ID
	rotated  vault.BootstrapRoles
	posts    []string // the claim that each POST reached
	deleted  []string
	post     string // what happens to a POST
	keepPod  bool   // the old pod does not stop
	ha       bool   // three voters
	// the cutover
	changes  []VaultFenceEntry // of the projects
	cutovers []VaultCutover
	saves    int         // committed records
	failSave int         // the one that is lost
	copyDir  string      // where the operator mounts an exported copy
	lostRows memoryStore // what the lost store had
	noBucket bool        // the object store came back empty
}

// lost is a portal that ends right before one commit.
func (f *recoveryFixture) lost(phase string) bool {
	f.saves++
	if f.saves == f.failSave || f.lose != "" && f.lose == phase {
		f.lose = ""
		return true
	}
	return false
}

func slotClaim(id string, slot int) string { return vaultNames{id: id, slot: slot}.claim(0).Name() }

func (f *recoveryFixture) names(slot int) vaultNames {
	return vaultNames{id: f.disk.in.ID, ha: f.ha, slot: slot}
}

// voter is the ordinal of the voter with this StatefulSet or pod.
func (f *recoveryFixture) voter(name string) int {
	for i := range vaultHAVoters {
		if n := f.names(0); n.set(i) == name || n.pod(i) == name {
			return i
		}
	}
	f.t.Fatal("not a voter", name)
	return 0
}

func (f *recoveryFixture) backup() *VaultBackup {
	in, _ := f.load()
	var store http.RoundTripper = f.store
	if f.noBucket {
		store = emptyStore{}
	}
	c := func() *s3.Client {
		return s3.New(s3.Options{BaseEndpoint: aws.String("https://store.invalid"), Region: storeRegion, UsePathStyle: true, RetryMaxAttempts: 1,
			HTTPClient: &http.Client{Transport: store}, Credentials: credentials.NewStaticCredentialsProvider("scoped", "scoped", ""),
			RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired, ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired})
	}
	return &VaultBackup{id: in.ID, sealID: in.Status.Vault.SealID, writer: c(), reader: c(), recoveryDir: f.copyDir}
}

func newRecoveryFixture(t *testing.T) *recoveryFixture {
	return recoveryFixtureOf(t, newInstallFixture(t, ""))
}

func recoveryFixtureOf(t *testing.T, i *installFixture) *recoveryFixture {
	t.Helper()
	i.disk.in.ServiceID = "loc-fixed"
	in, sec := i.load()
	in.ServiceID = "loc-fixed"
	i.commit(in, sec)
	i.until(vaultAwaitingCustody)
	in, sec = i.load()
	m := i.made
	f := &recoveryFixture{installFixture: i, store: memoryStore{}, copyDir: filepath.Join(t.TempDir(), "none"), original: in.Status.Vault.Workload.ClusterID, old: m.Roles, voters: map[string]string{}, ha: in.Spec.Vault.threeVoters()}
	if err := in.dropVaultBootstrap(f.keys, sec, true); err != nil {
		t.Fatal(err)
	}
	f.commit(in, sec)

	// What the first installation left on the cluster.
	names := f.names(0)
	f.core["storageclasses/std"] = f.disk.class
	for i := range in.Spec.Vault.voters() {
		f.set(i, 0)
		f.pod(i)
		f.voters[names.claim(i).Name()] = f.original
	}
	f.app["metadata"].(map[string]any)["uid"] = f.uid()
	if f.core["secrets/"+names.tls(0)] == nil || f.core["secrets/"+names.edgeTLS()] == nil {
		t.Fatal("no certificates")
	}

	w := in.Status.Vault.Workload
	now := time.Now().UTC().Add(-time.Hour)
	archive := snapshotArchive(t, 4000, true)
	sum := sha256.Sum256(archive)
	source := VaultSnapshot{InstallationID: in.ID, ClusterID: w.ClusterID, SealID: in.Status.Vault.SealID, ServerVersion: vault.ServerVersion, Voter: names.pod(0), TakenAt: now,
		Version: "v1", Size: int64(len(archive)), SHA256: hex.EncodeToString(sum[:]), Control: vault.RecoveryControl{Version: 1, Ciphertext: "vault:v1:" + base64.StdEncoding.EncodeToString(make([]byte, 32))}}
	if f.ha {
		source.Voters = names.haPods()
	}
	source.Object = "snapshots/" + w.ClusterID + "/" + source.SealID + "/" + now.Format("20060102T150405Z") + "-" + strings.Repeat("0", 32) + ".snap"
	f.store["/"+vaultBucket(in.ID)+"/"+source.Object] = archive
	head, err := f.backup().AppendFence(t.Context(), w.ClusterID, VaultJournalHead{}, VaultFenceEntry{Action: "genesis"})
	if err != nil {
		t.Fatal(err)
	}
	f.anchor = anchorFixture(t)
	if err := f.anchor.prepareIndependentVaultAnchor(in.ID, w.ClusterID, source.SealID); err != nil {
		t.Fatal(err)
	}
	if err := f.anchor.Advance(t.Context(), in.ID, w.ClusterID, source.SealID, VaultJournalHead{}, head); err != nil {
		t.Fatal(err)
	}
	custody := VaultCustodyChallenge{InstallationID: in.ID, SealID: source.SealID, Recipient: strings.Repeat("a", 40), KitSHA256: strings.Repeat("b", 64)}
	r := &vaultJobRecord{ID: in.ID, ClusterID: w.ClusterID, SealID: source.SealID, Head: head, LastGood: source, LastGoodHead: head,
		Site: &vaultSiteRecord{Location: in.ServiceID, Region: "az1", WorkloadDigest: vaultWorkloadDigest(in), BreakGlassDigest: strings.Repeat("a", 64),
			Custody: &VaultCustodyReceipt{InstallationID: in.ID, SealID: source.SealID, Recipient: custody.Recipient, KitSHA256: custody.KitSHA256, ConfirmedAt: now, ChallengeSHA256: custody.digest(kitAnswer)}}}
	if err := r.sealMaterial(f.keys, VaultEvidenceMaterial{EvidenceRoleID: m.Roles.Evidence.RoleID, EvidenceSecretID: m.Roles.Evidence.SecretID, SnapshotRoleID: m.Roles.Snapshot.RoleID, SnapshotSecretID: m.Roles.Snapshot.SecretID, Writer: m.Writer, Reader: m.Reader}); err != nil {
		t.Fatal(err)
	}
	f.job = must(json.Marshal(r))
	f.open(restoreFixtureCase)
	return f
}

// open is what BeginVaultRecovery commits; its checks have their own tests.
func (f *recoveryFixture) open(caseID string) {
	f.t.Helper()
	in, _ := f.load()
	r := f.record()
	head, err := f.anchor.FenceRecovery(f.t.Context(), in.ID, r.ClusterID, r.SealID, caseID)
	if err != nil {
		f.t.Fatal(err)
	}
	r.openCase(in, caseID, head, r.LastGood, VaultRecoveryRequest{PortalUntouched: true}, time.Now().UTC())
	f.job = must(json.Marshal(r))
}

func (f *recoveryFixture) record() *vaultJobRecord {
	r := new(vaultJobRecord)
	if err := json.Unmarshal(f.job, r); err != nil {
		f.t.Fatal(err)
	}
	return r
}

func (f *recoveryFixture) run() *vaultRecoveryRun {
	in, sec := f.load()
	r := f.record()
	return &vaultRecoveryRun{
		v: &vaultInstall{in: in, sec: sec, bom: f.bom.For(in.Spec), keys: f.keys, seed: f, wl: f, operation: r.Recovery.CaseID,
			es: &externalservice.ExternalService{Config: map[string]any{"provider": "proxmox", "region": "az1", "regions": map[string]any{"az1": map[string]any{}}}}},
		r: r, seed: f, wl: f, anchor: f.anchor,
		dial:   func(_, _, _ []byte) (vaultRestoreTarget, error) { return &targetVoter{f}, nil },
		backup: func(VaultEvidenceMaterial) (*VaultBackup, error) { return f.backup(), nil },
		bucket: func(context.Context, VaultEvidenceMaterial) error { f.noBucket = false; return nil },
		reload: func(context.Context) (*vaultJobRecord, error) { return f.record(), nil },
		save: func(_ context.Context, r *vaultJobRecord) error {
			if f.lost(r.Recovery.Phase) {
				return ErrVaultJobsState
			}
			f.job = must(json.Marshal(r))
			return nil
		},
		saveLogins: func(_ context.Context, sec *Secrets) error {
			in, _ := f.load()
			f.commit(in, sec)
			return nil
		},
		rebind: func(_ context.Context, in *Installation, sec *Secrets, r *vaultJobRecord) error {
			if f.lost(r.Recovery.Phase) {
				return ErrVaultJobsState
			}
			f.commit(in, sec)
			f.job = must(json.Marshal(r))
			return nil
		},
		projects: func(_ context.Context, in *Installation, q VaultCutover) ([]VaultFenceEntry, error) {
			if in.Status.Vault.Workload != f.record().Recovery.Target {
				f.t.Error("projects settled on another voter than the recorded one")
			}
			f.cutovers = append(f.cutovers, q)
			return f.changes, nil
		},
		snapshot: func(_ context.Context, r *vaultJobRecord) error {
			now := time.Now().UTC()
			next := r.LastGood
			next.TakenAt = now
			next.Object = "snapshots/" + next.ClusterID + "/" + next.SealID + "/" + now.Format("20060102T150405Z") + "-" + strings.Repeat("1", 32) + ".snap"
			r.LastGood, r.LastGoodHead = next, r.Head
			f.job = must(json.Marshal(r))
			return nil
		},
	}
}

func (f *recoveryFixture) next() (VaultInstallProgress, error) { return f.run().run(f.t.Context()) }

// again repeats the request after the restarted voter was waited for.
func (f *recoveryFixture) again() (VaultInstallProgress, error) {
	if p, err := f.next(); err != nil || p.Waiting == "" {
		return p, err
	}
	return f.next()
}

func (f *recoveryFixture) restore() (VaultRecoveryAction, error) {
	return f.run().restore(f.t.Context(), func() error { return nil })
}

func (f *recoveryFixture) ready() {
	f.t.Helper()
	for range 8 {
		if p, err := f.next(); err == nil && p.Phase == VaultRecoveryReady {
			return
		}
	}
	p, err := f.next()
	f.t.Fatal("target did not get ready", p, err)
}

// set is the StatefulSet of a voter as the application has it now.
func (f *recoveryFixture) set(i, slot int) {
	names := f.names(slot)
	spec := map[string]any{"nodeName": fmt.Sprint("machine-", i), "volumes": []any{map[string]any{"name": "data", "persistentVolumeClaim": map[string]any{"claimName": names.claim(i).Name()}}}}
	if i == 0 && dig(f.app, "spec", "source", "helm", "valuesObject", "bootstrap") == true {
		spec["volumes"] = append(spec["volumes"].([]any), map[string]any{"name": "bootstrap"})
	}
	f.core["statefulsets/"+names.set(i)] = map[string]any{"metadata": map[string]any{"resourceVersion": f.uid()}, "spec": map[string]any{
		"selector": map[string]any{"matchLabels": names.claim(i).Labels()}, "persistentVolumeClaimRetentionPolicy": map[string]any{"whenDeleted": "Retain"}, "template": map[string]any{"spec": spec}}}
}

func (f *recoveryFixture) pod(i int) {
	name := f.names(0).pod(i)
	spec := dig(f.core["statefulsets/"+f.names(0).set(i)], "spec", "template", "spec")
	pod := map[string]any{"metadata": map[string]any{"name": name, "uid": f.uid()}, "spec": spec,
		"status": map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": "True", "lastTransitionTime": "2026-01-02T03:04:05Z"}}}}
	if len(f.deleted) != 0 && slices.Equal(podClaims(pod), []string{f.names(0).claim(i).Name()}) {
		f.t.Fatal("a stopped voter runs on its old disk again", name)
	}
	f.core["pods/"+name] = pod
}

func (f *recoveryFixture) ApplyApplication(_ context.Context, app map[string]any) error {
	app["metadata"].(map[string]any)["uid"] = f.uid()
	source := dig(app, "spec", "source")
	app["status"] = map[string]any{"sync": map[string]any{"status": "Synced", "comparedTo": map[string]any{"source": source}}, "health": map[string]any{"status": "Healthy"}}
	f.app = app
	slot, _ := dig(source, "helm", "valuesObject", "dataSlot").(int)
	stage, _ := dig(source, "helm", "valuesObject", "haStage").(string)
	if f.ha != slices.Contains(vaultStages, stage) {
		f.t.Fatal("rendered another topology", stage)
	}
	names := f.names(slot)
	claim := names.claim(0).Name()
	pvc := f.core["persistentvolumeclaims/"+claim]
	if dig(source, "helm", "valuesObject", "bootstrap") != true {
		if f.voters[claim] != f.original {
			f.t.Fatal("rendered without a first-start file on a disk that is not restored", claim)
		}
		f.set(0, slot) // the chart updates OnDelete
		return f.join(slot, slices.Index(vaultStages, stage))
	}
	if pvc == nil {
		f.t.Fatal("voter without a claim", claim)
	}
	if stage != "" && stage != vaultStageSeed {
		f.t.Fatal("an empty voter with others", stage)
	}
	f.set(0, slot)
	f.pod(0)
	if f.voters[claim] == "" {
		f.voters[claim] = emptyVoterCluster
		f.bindTo(pvc, f.uid(), "pve1")
	}
	return nil
}

// join is what the cluster does with the voters after the first one.
func (f *recoveryFixture) join(slot, peers int) error {
	f.installFixture.voters = max(peers, 0) + 1
	names := f.names(slot)
	for i := 1; i <= peers; i++ {
		claim := names.claim(i).Name()
		if str(f.core["persistentvolumeclaims/"+claim], "status", "phase") != "Bound" {
			f.t.Fatal("started a voter before its disk was there", i)
		}
		if f.core["statefulsets/"+names.set(i)] == nil {
			f.set(i, slot)
			f.pod(i)
			f.voters[claim] = f.original
		}
	}
	return nil
}

// ReplaceCore gives a pending claim to a machine, and its disk is made there. A Secret gets new content.
func (f *recoveryFixture) ReplaceCore(_ context.Context, plural string, obj map[string]any) error {
	i, name := 0, str(obj, "metadata", "name")
	if plural == "secrets" { // of a renewal that began before the case
		f.core[plural+"/"+name] = obj
		return nil
	}
	if _, err := fmt.Sscanf(str(obj, "metadata", "annotations", selectedNodeKey), "machine-%d", &i); err != nil || i < 1 || plural != "persistentvolumeclaims" || str(obj, "status", "phase") != "Pending" || len(f.posts) == 0 {
		f.t.Fatal("wrong change of", plural, name, i, f.posts)
	}
	f.bindTo(f.core[plural+"/"+name], f.uid(), fmt.Sprint("pve", i+1))
	return nil
}

func (f *recoveryFixture) CreateVaultClaim(_ context.Context, q kamajik8s.VaultClaimRequest) (kamajik8s.StoreClaimCreated, error) {
	name := q.Name()
	if f.core["persistentvolumeclaims/"+name] != nil {
		f.t.Fatal("created over a claim")
	}
	f.core["persistentvolumeclaims/"+name] = map[string]any{"apiVersion": "v1", "kind": "PersistentVolumeClaim", "metadata": map[string]any{"name": name, "namespace": "vault", "uid": f.uid(), "resourceVersion": "created-rv",
		"labels":      q.Labels(),
		"annotations": map[string]any{"helm.sh/resource-policy": "keep", "argocd.argoproj.io/sync-options": "Prune=false", "proxcloud.io/vault-operation": q.Operation, "proxcloud.io/namespace-uid": q.NamespaceUID}},
		"spec":   map[string]any{"storageClassName": "std", "volumeMode": "Filesystem", "accessModes": []any{"ReadWriteOnce"}, "resources": map[string]any{"requests": map[string]any{"storage": strconv.Itoa(q.SizeGiB) + "Gi"}}},
		"status": map[string]any{"phase": "Pending"}}
	return kamajik8s.StoreClaimCreated{}, errors.New("connection reset") // the answer is always lost
}

func (f *recoveryFixture) DeleteApplicationUID(_ context.Context, _, _, uid string) error {
	if uid == "" || str(f.app, "metadata", "uid") != uid {
		f.t.Fatal("deleted another application")
	}
	f.app, f.deleted = nil, append(f.deleted, "application")
	return nil
}

func (f *recoveryFixture) DeleteCRRevision(_ context.Context, _, _, plural, _, name, revision string) error {
	if f.app != nil || plural != "statefulsets" || str(f.core[plural+"/"+name], "metadata", "resourceVersion") != revision {
		f.t.Fatal("Argo CD would make the voter again, or another object")
	}
	delete(f.core, plural+"/"+name)
	if !f.keepPod {
		delete(f.core, "pods/"+f.names(0).pod(f.voter(name)))
	}
	f.deleted = append(f.deleted, "statefulset")
	return nil
}

func (f *recoveryFixture) DeleteCoreUID(_ context.Context, plural, _, name, uid string) error {
	if str(f.core[plural+"/"+name], "metadata", "uid") != uid {
		f.t.Fatal("deleted", plural, name)
	}
	delete(f.core, plural+"/"+name)
	switch plural {
	case "pods":
		if f.core["secrets/"+f.names(0).bootstrap()] != nil {
			f.t.Fatal("restarted the voter before its first-start file was gone")
		}
		f.pod(f.voter(name))
	case "secrets":
	default:
		f.t.Fatal("deleted", plural, name)
	}
	return nil
}

func (f *recoveryFixture) ListPods(context.Context, string, string) ([]map[string]any, error) {
	pods := []map[string]any{{"metadata": map[string]any{"name": "edge"}, "spec": map[string]any{"volumes": []any{map[string]any{"name": "tls"}}}}}
	for key, o := range f.core {
		if strings.HasPrefix(key, "pods/") {
			pods = append(pods, o)
		}
	}
	return pods, nil
}

// targetVoter is what answers on the private address: the voter of the pod.
type targetVoter struct{ f *recoveryFixture }

func (v *targetVoter) claim() string {
	claims := podClaims(v.f.core["pods/bao-"+v.f.disk.in.ID+"-0"])
	if len(claims) != 1 {
		return ""
	}
	return claims[0]
}
func (v *targetVoter) ActiveCluster(context.Context) (string, error) {
	if id := v.f.voters[v.claim()]; id != "" {
		return id, nil
	}
	return "", vault.ErrUnavailable
}
func (v *targetVoter) VerifyActive(ctx context.Context, want string) error {
	if id, err := v.ActiveCluster(ctx); err != nil || id != want {
		return vault.ErrIdentity
	}
	return nil
}
func (v *targetVoter) WithVaultRestore(_ context.Context, role, secret string, use func(string) error) error {
	raw, _ := base64.StdEncoding.DecodeString(str(v.f.core["secrets/"+v.f.names(0).bootstrap()], "data", "initialize.json"))
	if v.f.voters[v.claim()] != emptyVoterCluster || role == "" || !bytes.Contains(raw, []byte(role)) || !bytes.Contains(raw, []byte(secret)) || bytes.Contains(raw, []byte(v.f.old.Provisioner.RoleID)) {
		return vault.ErrInvalid
	}
	return use("restore-token")
}
func (v *targetVoter) RestoreSnapshot(_ context.Context, token string, src io.Reader, size int64) error {
	v.f.posts = append(v.f.posts, v.claim())
	n, err := io.Copy(io.Discard, src)
	if token != "restore-token" || err != nil || n != size {
		return vault.ErrUnavailable
	}
	if v.f.post != "refused" {
		v.f.voters[v.claim()] = v.f.original
	}
	if v.f.post != "" {
		return vault.ErrUnavailable
	}
	return nil
}
func (v *targetVoter) RotateServiceLogins(_ context.Context, recovery vault.AppRole, next vault.BootstrapRoles) error {
	if v.f.voters[v.claim()] != v.f.original || recovery != v.f.old.Recovery {
		return vault.ErrDenied
	}
	v.f.rotated = next
	return nil
}
func (v *targetVoter) WithVaultEvidence(_ context.Context, role, secret string, use func(string) error) error {
	current := v.f.rotated.Evidence
	if v.f.voters[v.claim()] == v.f.original && current == (vault.AppRole{}) {
		current = v.f.old.Evidence
	}
	if (vault.AppRole{RoleID: role, SecretID: secret}) != current {
		return vault.ErrDenied
	}
	return use("evidence")
}
func (v *targetVoter) VerifyAudit(context.Context, string) error { return nil }
func (v *targetVoter) VerifyRecoveryControl(_ context.Context, _ string, c vault.RecoveryControl) error {
	if c != v.f.record().Recovery.Source.Control {
		return vault.ErrIdentity
	}
	return nil
}
func (v *targetVoter) RaftServers(ctx context.Context, token string) ([]vault.RaftServer, error) {
	return v.f.installFixture.RaftServers(ctx, token)
}
func (v *targetVoter) RaftHealth(ctx context.Context, token string) (map[string]bool, error) {
	return v.f.installFixture.RaftHealth(ctx, token)
}
func (v *targetVoter) CloseIdleConnections() {}

func TestVaultRecoveryRestoresOnANewDisk(t *testing.T) {
	for _, lose := range []string{"", vaultRecoverySourceOff, vaultRecoveryClaimed, vaultRecoveryStarting, VaultRecoveryReady, vaultRecoveryPosting} {
		t.Run("lost "+lose, func(t *testing.T) {
			f := newRecoveryFixture(t)
			in, _ := f.load()
			source := slotClaim(in.ID, 0)
			before := string(must(json.Marshal(f.core["persistentvolumeclaims/"+source])))
			f.lose = lose
			f.ready()
			target := slotClaim(in.ID, 1)
			rec := f.record().Recovery
			if rec.Target.DataSlot != 1 || rec.Target.VolumeUID == "" || rec.Target.ClaimUID == in.Status.Vault.Workload.ClaimUID || rec.Target.ClusterID != f.original || len(f.posts) != 0 {
				t.Fatalf("incomplete target %+v", rec.Target)
			}
			action, err := f.restore()
			if lose == vaultRecoveryPosting {
				if err == nil || len(f.posts) != 0 {
					t.Fatal("sent without a durable checkpoint", err)
				}
				action, err = f.restore()
			}
			if err != nil || action != VaultRebuildGrants || !slices.Equal(f.posts, []string{target}) || !slices.Equal(f.deleted, []string{"application", "statefulset"}) {
				t.Fatal("not restored once on the new disk", action, err, f.posts, f.deleted)
			}
			r := f.record()
			if r.Recovery.Phase != string(VaultRebuildGrants) || !r.closed() || r.Recovery.TargetVolumeUID != rec.Target.VolumeUID {
				t.Fatal("wrong end", r.Recovery.Phase)
			}
			if after := string(must(json.Marshal(f.core["persistentvolumeclaims/"+source]))); after != before {
				t.Fatal("the old disk's claim changed")
			}
			// The stored workload is still the old one, with logins of the new voter.
			in, sec := f.load()
			var login vaultAppRole
			if err := in.openVaultCredential(f.keys, vaultLoginPurpose, sec.Vault.Provisioner, &login); err != nil || login != f.rotated.Provisioner || login == f.old.Provisioner {
				t.Fatal("login not taken over", err)
			}
			if m, err := r.openMaterial(f.keys); err != nil || m.EvidenceSecretID != f.rotated.Evidence.SecretID {
				t.Fatal("evidence login not taken over", err)
			}
			if _, err := f.restore(); err == nil || len(f.posts) != 1 {
				t.Fatal("restored twice", err)
			}
			if spec := string(must(json.Marshal(f.app))); strings.Contains(spec, "secret_id") {
				t.Fatal("login in the Argo CD application")
			}
		})
	}
}

// A lost answer never sends the snapshot again. The new voter says what happened.
func TestVaultRecoveryLostReply(t *testing.T) {
	f := newRecoveryFixture(t)
	f.ready()
	f.post = "lost reply"
	if _, err := f.restore(); err != ErrVaultRestoreUncertain || f.record().Recovery.Phase != vaultRecoveryUncertain {
		t.Fatal(err)
	}
	if p, err := f.again(); err != nil || p.Phase != VaultRecoveryBackup || f.record().Recovery.Action != VaultRebuildGrants || len(f.posts) != 1 {
		t.Fatal("the restored voter was not recognized", p, err)
	}

	// The portal ended before it could write any outcome.
	f = newRecoveryFixture(t)
	f.ready()
	ready := f.job
	if _, err := f.restore(); err != nil {
		t.Fatal(err)
	}
	r := f.record()
	r.Recovery.Phase = vaultRecoveryPosting
	f.job = must(json.Marshal(r))
	installation, secrets := f.in, f.sec
	if p, err := f.again(); err != nil || p.Phase != VaultRecoveryBackup {
		t.Fatal("interrupted restore not settled", p, err)
	}
	// Its database was put back to before the restore.
	f.job, f.in, f.sec = ready, installation, secrets
	if _, err := f.restore(); err != ErrVaultRestoreUncertain {
		t.Fatal(err)
	}
	if p, err := f.again(); err != nil || p.Phase != VaultRecoveryBackup || len(f.posts) != 1 {
		t.Fatal("rolled back portal sent the snapshot again or got stuck", p, err)
	}
}

func TestVaultRecoveryNextCaseUsesTheNextDisk(t *testing.T) {
	f := newRecoveryFixture(t)
	in, _ := f.load()
	f.ready()
	f.post = "refused"
	if _, err := f.restore(); err != ErrVaultRestoreUncertain {
		t.Fatal(err)
	}
	for range 2 {
		if p, err := f.next(); err != nil || p.Phase != vaultRecoveryUncertain || p.Waiting == "" || len(f.posts) != 1 {
			t.Fatal("a spent case went on", p, err)
		}
	}
	first := f.record()
	ctx := t.Context()
	if f.anchor.ReplaceRecovery(ctx, in.ID, first.ClusterID, first.SealID, diskOp, secondCase) == nil {
		t.Fatal("replaced a case that is not recorded")
	}
	for range 2 { // a repeat after a lost answer
		if err := f.anchor.ReplaceRecovery(ctx, in.ID, first.ClusterID, first.SealID, restoreFixtureCase, secondCase); err != nil {
			t.Fatal(err)
		}
	}
	if f.anchor.Check(ctx, in.ID, first.ClusterID, first.SealID, first.Head) == nil {
		t.Fatal("a replaced case opened the scope")
	}
	if _, err := f.next(); err == nil {
		t.Fatal("the replaced case went on")
	}
	f.open(secondCase)
	f.post = ""
	f.ready()
	r := f.record()
	if len(r.RetainedDisks) != 1 || r.RetainedDisks[0] != first.Recovery.Target || r.Recovery.Target.DataSlot != 2 || !r.Recovery.StartedAt.Equal(first.Recovery.StartedAt) {
		t.Fatalf("earlier target forgotten or used again: %+v", r)
	}
	if action, err := f.restore(); err != nil || action != VaultRebuildGrants || !slices.Equal(f.posts, []string{slotClaim(in.ID, 1), slotClaim(in.ID, 2)}) {
		t.Fatal(action, err, f.posts)
	}
	for slot := range 3 {
		if f.core["persistentvolumeclaims/"+slotClaim(in.ID, slot)] == nil {
			t.Fatal("deleted the disk of slot", slot)
		}
	}
}

func TestVaultRecoveryWrongBytesAreNotSent(t *testing.T) {
	f := newRecoveryFixture(t)
	f.ready()
	in, _ := f.load()
	key := "/" + vaultBucket(in.ID) + "/" + f.record().Recovery.Source.Object
	good := f.store[key]
	bad := slices.Clone(good)
	bad[len(bad)-20] ^= 1
	f.store[key] = bad
	if _, err := f.restore(); err != ErrVaultRestore || len(f.posts) != 0 || f.record().Recovery.Phase != vaultRecoveryStopped {
		t.Fatal("sent bytes that are not the recorded ones", err, f.posts)
	}
	f.store[key] = good
	if p, err := f.next(); err != nil || p.Phase != VaultRecoveryReady {
		t.Fatal("nothing was sent, so the same case may try again", p, err)
	}
	if _, err := f.restore(); err != nil || len(f.posts) != 1 {
		t.Fatal(err)
	}
}

func TestVaultRecoveryStopsBeforeHarm(t *testing.T) {
	name := func(f *recoveryFixture) string { return "bao-" + f.disk.in.ID }
	for mode, tc := range map[string]struct {
		set   func(*recoveryFixture)
		phase string
		wait  bool
	}{
		"foreign application": {func(f *recoveryFixture) {
			dig(f.app, "metadata", "labels").(map[string]any)["proxcloud.io/platform-installation"] = "pi-00000000"
		}, vaultRecoveryFenced, false},
		"claims go with the voter": {func(f *recoveryFixture) {
			dig(f.core["statefulsets/"+name(f)], "spec", "persistentVolumeClaimRetentionPolicy").(map[string]any)["whenDeleted"] = "Delete"
		}, vaultRecoveryFenced, false},
		"other namespace":    {func(f *recoveryFixture) { f.disk.ns["metadata"].(map[string]any)["uid"] = diskClass }, vaultRecoveryFenced, false},
		"old pod still runs": {func(f *recoveryFixture) { f.keepPod = true }, vaultRecoveryFenced, true},
		"lost certificates":  {func(f *recoveryFixture) { delete(f.core, "secrets/"+name(f)+"-tls") }, vaultRecoveryClaimed, false},
		"another reader of a disk": {func(f *recoveryFixture) {
			f.core["pods/debug"] = map[string]any{"metadata": map[string]any{"name": "debug"}, "spec": dig(f.core["pods/"+name(f)+"-0"], "spec")}
		}, vaultRecoveryFenced, true},
	} {
		t.Run(mode, func(t *testing.T) {
			f := newRecoveryFixture(t)
			tc.set(f)
			var p VaultInstallProgress
			var err error
			for range 3 {
				p, err = f.next()
			}
			var stop VaultInstallStop
			if p.Phase != tc.phase || tc.wait != (err == nil && p.Waiting != "") || !tc.wait && !errors.As(err, &stop) {
				t.Fatal("did not stop there", p, err)
			}
			in, _ := f.load()
			if tc.phase == vaultRecoveryFenced && f.core["persistentvolumeclaims/"+slotClaim(in.ID, 1)] != nil {
				t.Fatal("made a disk before the old voter was gone")
			}
		})
	}

	// A claim of someone else keeps its slot, and the next one is used.
	f := newRecoveryFixture(t)
	in, _ := f.load()
	foreign := map[string]any{"metadata": map[string]any{"uid": diskClass}}
	f.core["persistentvolumeclaims/"+slotClaim(in.ID, 1)] = foreign
	f.ready()
	if f.record().Recovery.Target.DataSlot != 2 || len(foreign) != 1 {
		t.Fatal("used or changed a claim that is not ours")
	}
	if _, err := f.restore(); err != nil || f.posts[0] != slotClaim(in.ID, 2) {
		t.Fatal(err, f.posts)
	}
}

// After a cutover to the restored voter, the disks that stay are the first one
// and those of replaced cases.
func TestVaultVolumesAfterARestore(t *testing.T) {
	in, sec := vaultSealFixture(t)
	settleVault(t, in, sec, testCertKeys(t), *vaultBOM(t).Feature(FeatureVault))
	pv := func(w VaultWorkload) map[string]any {
		at := *in
		at.Status.Vault = &VaultStatus{Workload: w}
		o := vaultPV(&at)
		o["spec"].(map[string]any)["claimRef"].(map[string]any)["name"] = slotClaim(in.ID, w.DataSlot)
		return o
	}
	first := in.Status.Vault.Workload
	disk := func(slot int, claim, volume string) VaultWorkload {
		w := first
		w.DataSlot, w.ClaimUID, w.VolumeUID, w.VolumeHandle = slot, claim, volume, "lab/pve1/local-lvm/vm-9999-pvc-"+claim
		return w
	}
	replaced := disk(1, "10000000-0000-4000-8000-000000000001", "10000000-0000-4000-8000-000000000002")
	current := disk(2, "20000000-0000-4000-8000-000000000001", "20000000-0000-4000-8000-000000000002")
	in.Status.Vault.Workload = current
	if err := in.vaultHeld(); err != nil {
		t.Fatal(err)
	}
	if r := in.recordedVault(); r.DataSlot != 2 {
		t.Fatal("an Apply would render slot", r.DataSlot)
	}
	pvs, retained := []map[string]any{pv(first), pv(replaced), pv(current)}, []VaultWorkload{replaced, first}
	if err := in.vaultVolumes(pvs, retained); err != nil {
		t.Fatal(err)
	}
	if err := in.vaultVolumes(pvs[2:], retained); err != nil {
		t.Fatal("an old disk is not needed:", err)
	}
	if in.vaultVolumes(pvs, retained[:1]) == nil {
		t.Error("accepted a disk that nothing records")
	}
	if in.vaultVolumes(pvs[:2], retained) == nil {
		t.Error("went on without the current disk")
	}
	pvs[1]["metadata"].(map[string]any)["uid"] = diskOp
	if in.vaultVolumes(pvs, retained) == nil {
		t.Error("accepted another volume of a retained claim")
	}
}

func TestVaultRecoveryKitAnswer(t *testing.T) {
	c := newRecoveryFixture(t).record().Site.Custody
	if !c.opened(kitAnswer) || c.opened(strings.Repeat("0", 32)) || c.opened("") || (*VaultCustodyReceipt)(nil).opened(kitAnswer) {
		t.Fatal("wrong decision about the recovery kit")
	}
	other := *c
	other.SealID = "other"
	if other.opened(kitAnswer) {
		t.Fatal("answer of another seal accepted")
	}
}
