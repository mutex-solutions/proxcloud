//go:build integration

package platformlife

import (
	"context"
	"net/http"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/mutex-solutions/proxcloud/internal/cloud/client"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// The phase, the workload and the sealed material are one commit, from the
// phase that was read; a site without the Vault chart is refused before that.
func TestVaultInstallCheckpoint(t *testing.T) {
	ctx := t.Context()
	pg, err := tcpostgres.Run(ctx, "postgres:17-alpine", tcpostgres.WithDatabase("vault"), tcpostgres.WithUsername("fixture"), tcpostgres.WithPassword("fixture"), tcpostgres.BasicWaitStrategies(),
		testcontainers.CustomizeRequest(testcontainers.GenericContainerRequest{ContainerRequest: testcontainers.ContainerRequest{Name: "vault-install-" + pgdoc.NewID()}}))
	if err != nil {
		t.Fatal(err)
	}
	defer testcontainers.TerminateContainer(pg)
	db, err := pgdoc.Connect(ctx, must(pg.ConnectionString(ctx, "sslmode=disable")))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close(ctx)
	f := newInstallFixture(t, "")
	s := NewStore(db, textcrypt.New("fixture-key"))
	s.Keys = f.keys
	if err := s.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	in, sec := f.load()
	if _, err := s.installations().InsertOne(ctx, in); err != nil {
		t.Fatal(err)
	}
	if err := s.secrets().Upsert(ctx, in.ID, sec); err != nil {
		t.Fatal(err)
	}
	if _, err := in.prepareVaultBootstrap(f.keys, sec, time.Now()); err != nil {
		t.Fatal(err)
	}
	next, w := in.Status.Vault.Onboarding, VaultWorkload{Host: "vault.example.invalid", ClusterID: installCluster}
	next.Phase = vaultStarting
	if err := s.saveVaultInstall(ctx, in, sec, next, pgdoc.M{"status.vault.workload": w, "status.components": []ComponentStatus{{Name: FeatureVault}}}); err != nil {
		t.Fatal(err)
	}
	saved := must(s.Get(ctx, in.ID))
	if saved.Status.Vault.Onboarding != next || saved.Status.Vault.Workload != w || saved.Status.Vault.SealID != in.Status.Vault.SealID || len(saved.Status.Components) != 1 {
		t.Fatalf("incomplete checkpoint %+v", saved.Status.Vault)
	}
	if stored := must(s.Secrets(ctx, in.ID)); *stored.Vault != *sec.Vault {
		t.Fatal("bootstrap material not kept")
	}
	if s.saveVaultInstall(ctx, in, sec, next, pgdoc.M{}) == nil {
		t.Fatal("checkpoint from a phase that is over")
	}
	jobs := NewVaultJobs(s, true, nil, nil)
	if _, err := s.ContinueVaultInstall(ctx, in.ID, diskNS, jobs, f.disk); VaultRefusal(err, nil) == nil {
		t.Fatal("another operation", err)
	}
	if p, err := s.ContinueVaultInstall(ctx, in.ID, diskOp, jobs, f.disk); err == nil || p.Phase != vaultStarting {
		t.Fatal("unfit site", p, err)
	}
	if err := db.WithTryAdvisoryLock(ctx, "platform-run:"+in.ID, func(context.Context) error {
		if _, err := s.ContinueVaultInstall(ctx, in.ID, diskOp, jobs, f.disk); err != ErrRunActive {
			t.Error("ran beside another change", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// The enrollment runs inside the platform-run lock of vault/continue: the real
// login and journal steps take that lock again on the same session. An
// interrupted genesis settles on the same record.
func TestVaultEnrollUnderInstallLock(t *testing.T) {
	ctx := t.Context()
	db := vaultTestDB(t)
	f := newInstallFixture(t, "no anchor")
	f.cluster = testVaultCluster
	f.until(vaultEnrolling)
	in, sec := f.load()
	identity, role := vaultTLSIdentity{f.made.ServerCA.Cert, f.made.Client.Cert, f.made.Client.Key}, f.made.Roles.Provisioner
	sec.Vault.RuntimeTLS, sec.Vault.Provisioner = vaultCredentialBlob{}, vaultCredentialBlob{}
	in.ServiceID, in.ProvisionedBy, in.Status.Providers, in.Status.BOM = "loc-fixed", ByPortal, &ProviderIDs{ObjectStorage: "store"}, &BOMRef{Release: "unknown"}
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
	backup, bucket, _, _ := vaultJournalFixture(t)
	clear(bucket.rows)
	private, err := in.newRenderVault(false).PrivateClient(identity.CA, identity.Cert, identity.Key)
	if err != nil {
		t.Fatal(err)
	}
	anchor := anchorFixture(t)
	jobs := NewVaultJobs(s, true, nil, anchor)
	r := f.made.Roles
	material := VaultEvidenceMaterial{EvidenceRoleID: r.Evidence.RoleID, EvidenceSecretID: r.Evidence.SecretID, SnapshotRoleID: r.Snapshot.RoleID, SnapshotSecretID: r.Snapshot.SecretID, Writer: f.made.Writer, Reader: f.made.Reader}
	genesis := func(ctx context.Context, m VaultEvidenceMaterial) error {
		return jobs.prepareSiteEvidence(ctx, in.ID, "az1", true, m, func(context.Context, *Installation, VaultEvidenceMaterial) (vaultEvidenceRuntime, error) {
			return vaultEvidenceRuntime{Client: private, Backup: backup, Roles: writingAudit{}, Material: m}, nil
		})
	}
	locked := func(fn func(context.Context) error) error {
		t.Helper()
		ran := false
		err := db.WithTryAdvisoryLock(ctx, "platform-run:"+in.ID, func(lc context.Context) error { ran = true; return fn(lc) })
		if !ran {
			t.Fatal("no lock")
		}
		return err
	}
	if err := locked(func(lc context.Context) error {
		if err := s.SaveVaultProvisioner(lc, in.ID, identity.CA, identity.Cert, identity.Key, role.RoleID, role.SecretID); err != nil {
			return err
		}
		if stored, err := in.vaultProvisionerStored(s.Keys, must(s.Secrets(lc, in.ID)), identity, role); err != nil || !stored {
			t.Error("login not stored", err)
		}
		return genesis(lc, material)
	}); err != ErrVaultJournal {
		t.Fatal("without the operator's continuity scope the journal stays open", err)
	}
	if job := must(s.vaultJob(ctx, in.ID)); job == nil || !job.closed() || !job.matchesSite(in) {
		t.Fatal("no resumable record", job)
	}
	// An interrupted enrollment is the only one that may have that record.
	if _, _, err := s.vaultOnboardingSite(ctx, in); err != ErrVaultUnavailable { // the last check: the release is unknown
		t.Fatal("the record of its own genesis stops the enrollment", err)
	}
	edged := *in
	edged.Status.Vault = &VaultStatus{SealID: in.Status.Vault.SealID, Onboarding: in.Status.Vault.Onboarding, Workload: in.Status.Vault.Workload, Native: VaultNativeRecord{TLSSecretUID: diskOp}}
	if _, _, err := s.vaultOnboardingSite(ctx, &edged); err != ErrVaultUnavailable {
		t.Fatal("the workload edge stops the enrollment", err)
	}
	early := *in
	early.Status.Vault = &VaultStatus{SealID: in.Status.Vault.SealID, Onboarding: in.Status.Vault.Onboarding}
	early.Status.Vault.Onboarding.Phase = vaultStarting
	if _, _, err := s.vaultOnboardingSite(ctx, &early); err != ErrVaultPreserved {
		t.Fatal("a journal record before the voter", err)
	}
	if anchor.Prepared(ctx, in.ID, testVaultCluster, in.Status.Vault.SealID) == nil {
		t.Fatal("missing scope is prepared")
	}
	if err := anchor.prepareIndependentVaultAnchor(in.ID, testVaultCluster, in.Status.Vault.SealID); err != nil {
		t.Fatal(err)
	}
	if err := anchor.Prepared(ctx, in.ID, testVaultCluster, in.Status.Vault.SealID); err != nil {
		t.Fatal(err)
	}
	other := material
	other.EvidenceSecretID = diskOp
	if err := locked(func(lc context.Context) error { return genesis(lc, other) }); err != ErrVaultAccessClosed {
		t.Fatal("other logins took over the record", err)
	}
	var first vaultJobRecord
	for range 2 {
		if err := locked(func(lc context.Context) error { return genesis(lc, material) }); err != nil {
			t.Fatal(err)
		}
		job := must(s.vaultJob(ctx, in.ID))
		if job.closed() || job.Head.Sequence != 1 || len(bucket.rows) != 1 || anchor.Check(ctx, job.ID, job.ClusterID, job.SealID, job.Head) != nil {
			t.Fatal("genesis not settled once", job.Head, len(bucket.rows))
		}
		if first.Head.valid() && first.Head != job.Head {
			t.Fatal("a repeat moved the head")
		}
		first = *job
	}
	// Another holder of the lock still keeps both out.
	if err := locked(func(context.Context) error {
		if err := genesis(ctx, material); err == nil {
			t.Error("genesis beside another change")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// writingAudit is a voter whose evidence login works.
type writingAudit struct{}

func (writingAudit) WithVaultEvidence(context.Context, string, string, func(string) error) error {
	return nil
}
func (writingAudit) WithVaultSnapshot(context.Context, string, string, func(string) error) error {
	return ErrVaultBackup
}

// storeRedirect sends requests for the pinned store to the test's container.
// The signed Host stays.
type storeRedirect string

func (to storeRedirect) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	if r.Host == "" {
		r.Host = r.URL.Host
	}
	r.URL.Scheme, r.URL.Host = "http", string(to)
	return http.DefaultTransport.RoundTrip(r)
}

// The pinned RustFS takes the bucket, the two users and the first journal
// record with the limited keys alone, and a repeat changes nothing.
func TestVaultBackupUsersOnRustFS(t *testing.T) {
	ctx := t.Context()
	root := S3Key{AccessKey: "pctestrootaccess", SecretKey: strings.Repeat("0123456789abcdef", 2)}
	image := must(Current()).BOM.Images.Rustfs
	if out, err := exec.CommandContext(ctx, "docker", "pull", "-q", image).CombinedOutput(); err != nil { // not on the start's clock
		t.Fatalf("pull %s: %v %s", image, err, out)
	}
	c, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{Started: true, ContainerRequest: testcontainers.ContainerRequest{
		Image: image, ExposedPorts: []string{"9000/tcp"}, Name: "vault-store-" + pgdoc.NewID(),
		Env:        map[string]string{"RUSTFS_ACCESS_KEY": root.AccessKey, "RUSTFS_SECRET_KEY": root.SecretKey, "RUSTFS_CONSOLE_ENABLE": "false"},
		WaitingFor: wait.ForHTTP("/health").WithPort("9000/tcp").WithStartupTimeout(90 * time.Second)}})
	if err != nil {
		t.Fatal(err)
	}
	defer testcontainers.TerminateContainer(c)
	store := storeRedirect(must(c.PortEndpoint(ctx, "9000/tcp", "")))
	in, sec, keys := vaultBootstrapFixture(t)
	in.Status.StoreBootstrapDone = true
	in.Spec.ObjectStore.TLS = &StoreTLS{Mode: StoreTLSUpload}
	m, err := in.prepareVaultBootstrap(keys, sec, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	free := func() error {
		return in.checkVaultBackupUsers(ctx, root, m.Writer, m.Reader, func(ctx context.Context, cfg client.ObjectStoreConfig, user string) (bool, error) {
			cfg.InternalHTTP = &http.Client{Transport: store}
			return client.InternalUserExists(ctx, cfg, user)
		})
	}
	// The admin API answers 503 for some seconds after /health does.
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(500 * time.Millisecond) {
		if err := free(); err == nil {
			break
		} else if time.Now().After(deadline) {
			t.Fatal("empty store refused", err)
		}
	}
	var head VaultJournalHead
	for range 2 {
		b, err := in.prepareVaultBackupStore(ctx, root, m.Writer, m.Reader, func(ctx context.Context, cfg client.ObjectStoreConfig, bucket, user, secret string, policy map[string]any) error {
			cfg.InternalHTTP = &http.Client{Transport: store}
			return client.EnsureInternalBucket(ctx, cfg, bucket, user, secret, policy)
		})
		if err != nil {
			t.Fatal(err)
		}
		vaultBackupHTTP(b.writer).Transport, vaultBackupHTTP(b.reader).Transport = store, store
		got, err := b.AppendFence(ctx, testVaultCluster, VaultJournalHead{}, VaultFenceEntry{Action: "genesis"})
		if err != nil || head.valid() && got != head {
			t.Fatal("genesis with the limited keys", err)
		}
		head = got
		if err := b.WalkFence(ctx, testVaultCluster, head, ignoreVaultFence); err != nil {
			t.Fatal(err)
		}
		b.writer, b.reader = b.reader, b.writer
		if _, err := b.AppendFence(ctx, installCluster, VaultJournalHead{}, VaultFenceEntry{Action: "genesis"}); err == nil {
			t.Fatal("the reader can write")
		}
	}
	if err := free(); err == nil || !strings.Contains(err.Error(), m.Writer.AccessKey) {
		t.Fatal("users of another onboarding not seen", err)
	}
}
