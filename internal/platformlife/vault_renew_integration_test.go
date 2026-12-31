//go:build integration

package platformlife

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// The renewal behind the operator's route, on stored records: also when an
// answer is lost, and the portal opens Vault again when the old certificates have ended.
func TestVaultRenewCertificatesOnRecords(t *testing.T) {
	ctx, db := t.Context(), vaultTestDB(t)
	f := newRenewSite(t, 1, time.Now().Add(-time.Hour))
	sha, current := strings.Repeat("b", 64), Current
	Current = func() (Embedded, error) { return Embedded{SHA256: sha, BOM: f.bom}, nil }
	t.Cleanup(func() { Current = current })
	in, sec := f.load()
	in.ProvisionedBy, in.Status.BOM = ByPortal, &BOMRef{Release: f.bom.Release, SHA256: sha}
	s := NewStore(db, textcrypt.New("fixture-key"))
	s.Keys = f.keys
	if err := s.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	must(s.installations().InsertOne(ctx, in))
	must(s.vaultJobs().InsertOne(ctx, f.record()))
	if err := s.secrets().Upsert(ctx, in.ID, sec); err != nil {
		t.Fatal(err)
	}
	// The voter sees what is stored now.
	sync := func() *vaultJobRecord {
		t.Helper()
		in, sec, r := must(s.Get(ctx, in.ID)), must(s.Secrets(ctx, in.ID)), must(s.vaultJob(ctx, in.ID))
		f.commit(in, sec)
		f.job = must(json.Marshal(r))
		return r
	}
	sync()
	jobs := NewVaultJobs(s, true, nil, nil)
	jobs.evidence, jobs.cluster = f.evidence, f

	if c := must(jobs.Status(ctx, in.ID)).Certificates; c == nil || !c.Warn || c.Renewing || time.Until(c.ExpiresAt) > 0 {
		t.Fatalf("ended certificates not shown: %+v", c)
	}
	r := f.record()
	r.Recovery.Phase = vaultRecoveryFenced
	if err := s.saveVaultJob(ctx, r); err != nil {
		t.Fatal(err)
	}
	if _, err := jobs.RenewCertificates(ctx, in.ID); VaultRefusal(err, nil) == nil || len(f.changes) != 0 {
		t.Fatal("renewed in a recovery case", err)
	}
	if err := s.saveVaultJob(ctx, f.record()); err != nil {
		t.Fatal(err)
	}

	var issued string
	for i := 0; ; i++ {
		p, err := jobs.RenewCertificates(ctx, in.ID)
		if err != nil || i > 8 {
			t.Fatal(p, err, f.changes)
		}
		if p.Phase == vaultRenewed {
			break
		}
		if r := sync(); !r.matchesSite(must(s.Get(ctx, in.ID))) {
			t.Fatal("the record does not match its Vault")
		}
		if c := must(jobs.Status(ctx, in.ID)).Certificates; p.Waiting == "" || c == nil || !c.Renewing {
			t.Fatalf("open renewal not shown: %+v %+v", p, c)
		}
		if sum := must(s.Get(ctx, in.ID)).Status.Vault.Workload.ClientCertSum; issued != "" && sum != issued {
			t.Fatal("a repeat made other certificates")
		} else {
			issued = sum
		}
		f.settle()
	}
	sync()
	c := must(jobs.Status(ctx, in.ID)).Certificates
	if c == nil || c.Warn || c.Renewing || time.Until(c.ExpiresAt) < 700*24*time.Hour || issued == in.Status.Vault.Workload.ClientCertSum {
		t.Fatalf("%+v", c)
	}
	if m := f.bootstrap(); !m.Replaces.IsZero() || len(m.Server.Key)+len(m.Edge.Key)+len(m.Client.Key) != 0 || len(m.ServerCA.Key) == 0 {
		t.Fatal("kept used keys, or lost an authority")
	}
	if voters, err := jobs.Voters(ctx, in.ID); err != nil || len(voters) != 1 || !voters[0].Ready {
		t.Fatal(voters, err)
	}
}
