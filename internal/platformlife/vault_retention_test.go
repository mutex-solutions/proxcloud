package platformlife

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/client"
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
	if b, err := in.prepareVaultBackupStore(t.Context(), root, writer, reader, func(context.Context, client.ObjectStoreConfig, string, string, string, map[string]any) error {
		return errors.New("private diagnostic")
	}); b != nil || err != ErrVaultBackup {
		t.Error("failed provisioning returned client or raw error")
	}
}
