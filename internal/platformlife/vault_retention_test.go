package platformlife

import (
	"context"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/client"
	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
)

func TestVaultBackupRetentionAndAge(t *testing.T) {
	for copies, days := range map[int64]int{5: 0, 6: 1, 9: 1, 10: 2, 29: 6, 30: 7, 50: 7} {
		s := VaultSpace{Capacity: 10000, Free: 10000, WALReserve: 100, Budget: copies*100 + 7, Used: 7}
		got, err := s.RetentionDays(100)
		if got != days || (err == nil) != (days != 0) {
			t.Errorf("%d slots: got %d days (%v)", copies, got, err)
		}
		s.Free = 2199 // one byte below the one-day floor after WAL and spare
		if _, err := s.RetentionDays(100); err != ErrVaultSpace {
			t.Error("accepted insufficient physical space")
		}
	}
	b, _, m, _ := restoreFixture(t)
	for _, tc := range []struct {
		age    time.Duration
		failed bool
		want   VaultBackupHealth
	}{
		{-time.Minute, false, VaultBackupHealth{true, true, true}},
		{time.Hour, false, VaultBackupHealth{}},
		{time.Hour, true, VaultBackupHealth{Warn: true}},
		{6 * time.Hour, false, VaultBackupHealth{Due: true}},
		{12 * time.Hour, false, VaultBackupHealth{true, true, true}},
	} {
		if got := b.Health(m.TakenAt.Add(tc.age), m, tc.failed); got != tc.want {
			t.Errorf("%s: %#v", tc.age, got)
		}
	}
	if !b.Health(time.Now(), VaultSnapshot{}, false).Critical {
		t.Error("no verified snapshot should be critical")
	}
}

func TestVaultBackupScopedProvisioning(t *testing.T) {
	in, _ := vaultSealFixture(t)
	in.Status.StoreBootstrapDone = true
	in.Status.Vault = &VaultStatus{SealID: "generation-1"}
	in.Spec.ObjectStore.TLS = &StoreTLS{Mode: StoreTLSUpload}
	root := S3Key{AccessKey: "admin-fixture", SecretKey: strings.Repeat("a", 32)}
	writer := S3Key{AccessKey: "pc-vault-write-" + in.ID, SecretKey: strings.Repeat("w", 32)}
	reader := S3Key{AccessKey: "pc-vault-read-" + in.ID, SecretKey: strings.Repeat("r", 32)}
	seen := map[string]map[string][]string{}
	setup := func(_ context.Context, cfg client.ObjectStoreConfig, bucket, user, secret string, policy map[string]any) error {
		if cfg.InternalHTTP == nil || cfg.InternalHTTP.CheckRedirect(nil, nil) != http.ErrUseLastResponse || cfg.InternalHTTP.Transport.(*http.Transport).TLSClientConfig.ServerName != "s3.example.invalid" {
			t.Fatal("admin setup not pinned")
		}
		if cfg.S3Endpoint != "https://s3.example.invalid:9444" || cfg.AdminURL != cfg.S3Endpoint || cfg.AdminAccessKey != root.AccessKey || cfg.AdminSecretKey != root.SecretKey || bucket != "pc-vault-snapshots-pi-1234abcd" {
			t.Error("wrong provisioning scope")
		}
		if user == writer.AccessKey && secret != writer.SecretKey || user == reader.AccessKey && secret != reader.SecretKey {
			t.Error("wrong user secret")
		}
		seen[user] = map[string][]string{}
		for _, statement := range policy["Statement"].([]any) {
			s := statement.(map[string]any)
			if s["Effect"] != "Allow" || len(s["Resource"].([]string)) != 1 {
				t.Error("unexpected policy shape")
			}
			seen[user][s["Resource"].([]string)[0]] = s["Action"].([]string)
		}
		return nil
	}
	if _, err := in.prepareVaultBackupStore(t.Context(), root, writer, reader, setup); err != nil {
		t.Fatal(err)
	}
	arn := "arn:aws:s3:::pc-vault-snapshots-pi-1234abcd"
	want := map[string]map[string][]string{
		writer.AccessKey: {arn + "/snapshots/*": {"s3:PutObject", "s3:AbortMultipartUpload"}, arn + "/fence/*": {"s3:PutObject"}},
		reader.AccessKey: {arn: {"s3:ListBucket"}, arn + "/snapshots/*": {"s3:GetObjectVersion"}, arn + "/fence/*": {"s3:GetObject"}},
	}
	if !reflect.DeepEqual(seen, want) {
		t.Error("expected exact, non-overlapping scoped policies")
	}
	if _, err := in.prepareVaultBackupStore(t.Context(), writer, writer, reader, setup); err != ErrVaultBackup {
		t.Error("admin reuse allowed")
	}
	// Only names that nobody has are taken, and an unread store is not an empty one.
	for _, tc := range []struct {
		known, root string
		err         error
		want        string
	}{
		{"", root.AccessKey, nil, ""}, {writer.AccessKey, root.AccessKey, nil, writer.AccessKey}, {reader.AccessKey, root.AccessKey, nil, reader.AccessKey},
		{"", root.AccessKey, errors.New("private diagnostic"), ErrVaultBackup.Error()}, {"", "", nil, ErrVaultBackup.Error()},
	} {
		err := in.checkVaultBackupUsers(t.Context(), S3Key{AccessKey: tc.root, SecretKey: root.SecretKey}, writer, reader, func(_ context.Context, cfg client.ObjectStoreConfig, user string) (bool, error) {
			if cfg.AdminURL != "https://s3.example.invalid:9444" || cfg.InternalHTTP == nil || cfg.AdminAccessKey != root.AccessKey {
				t.Error("store read outside the pinned transport")
			}
			return user == tc.known, tc.err
		})
		if (err == nil) != (tc.want == "") || err != nil && !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%+v: %v", tc, err)
		}
	}
	if b, err := in.prepareVaultBackupStore(t.Context(), root, writer, reader, func(context.Context, client.ObjectStoreConfig, string, string, string, map[string]any) error {
		return errors.New("store said no to " + root.SecretKey + writer.SecretKey)
	}); b != nil || !errors.Is(err, ErrVaultBackup) || !strings.HasSuffix(err.Error(), "store said no to ******") {
		t.Error("failed provisioning returned client, no cause or a key", err)
	}
}

func TestVaultCaptureExpiryRequiresProtectedOwnership(t *testing.T) {
	b, fake := testVaultBackup(t, "different bytes")
	archive := snapshotArchive(t, 4000, true)
	r := vaultJobRecord{ID: b.id, SealID: b.sealID, ClusterID: testVaultCluster, RetentionDays: 1,
		Head: VaultJournalHead{Sequence: 1, SHA256: strings.Repeat("a", 64)}}
	_, err := b.saveStream(t.Context(), func(ctx context.Context, limit int64, consume func(io.Reader) error) error {
		return archive.Snapshot(ctx, "reader", limit, consume)
	}, r.ClusterID, vaultPeers{Voter: "bao-" + b.id + "-0"}, 1<<20, roomForSnapshot, vault.RecoveryControl{}, func(_ context.Context, m VaultSnapshot) error {
		if m.Version == "" && fake.started != 0 || m.Version != "" && fake.reads != 0 {
			t.Fatal("ownership was not checkpointed before S3 operation")
		}
		return r.recordVaultCapture(m)
	})
	if err != ErrVaultBackup || len(r.Captures) != 1 || r.Captures[0].Version != "v1" {
		t.Fatal("lost ownership of the completed version when readback failed", err)
	}
	old := r.Captures[0]
	later := old.TakenAt.Add(24 * time.Hour)
	// No copy was ever verified: a failed one must not stay for ever.
	if soon := old.TakenAt.Add(vaultAttemptTimeout); !r.captureExpired(old, soon) || r.captureExpired(old, soon.Add(-time.Second)) {
		t.Fatal("unverified version did not honor the interruption timeout")
	}
	r.LastGood, r.LastGoodHead = old.VaultSnapshot, r.Head
	r.keepVerifiedCapture(r.LastGood)
	if old = r.Captures[0]; len(r.Captures) != 1 || !old.Verified {
		t.Fatal("replaced last good copy not kept for the window")
	}
	if r.captureExpired(old, later) {
		t.Fatal("last good snapshot can expire")
	}
	pos := len(r.LastGood.Object) - len(".snap") - 1
	replacement := "a"
	if r.LastGood.Object[pos] == 'a' {
		replacement = "b"
	}
	r.LastGood.Object = r.LastGood.Object[:pos] + replacement + ".snap"
	if !r.captureExpired(old, later) || r.captureExpired(old, later.Add(-time.Second)) {
		t.Fatal("retention did not honor the saved window")
	}
	orphan := old
	orphan.Version, orphan.Size, orphan.SHA256, orphan.Verified = "", 0, "", false
	if !r.captureExpired(orphan, later) || r.captureExpired(orphan, old.TakenAt.Add(vaultAttemptTimeout-time.Second)) {
		t.Fatal("abandoned upload did not honor the interruption timeout")
	}
	other := old
	other.Object = "fence/entry"
	if r.captureExpired(other, later) {
		t.Fatal("expiry crossed into the journal")
	}
	r.Captures = nil
	r.keepVerifiedCapture(old.VaultSnapshot)
	if len(r.Captures) != 1 || r.Captures[0] != old {
		t.Fatal("copy from before retention not recorded")
	}
	r.Recovery.Phase = vaultRecoveryFenced
	if r.captureExpired(old, later) || r.captureExpired(orphan, later) {
		t.Fatal("expiry ran during recovery")
	}
}
