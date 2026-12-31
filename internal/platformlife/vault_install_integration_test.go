//go:build integration

package platformlife

import (
	"context"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	tcpostgres "github.com/testcontainers/testcontainers-go/modules/postgres"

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
