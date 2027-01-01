package s3meter_test

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/s3meter"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/billingjob"
	"github.com/mutex-solutions/proxcloud/internal/platform/org"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
)

func TestCaptureOwnersTracksNativeMovesWithoutUsageLedger(t *testing.T) {
	db := s3meter.PostgresFixture(t)
	ctx := t.Context()
	job := billingjob.New(billingjob.Deps{DB: db, Billing: billing.NewRepo(db), Pricing: pricing.NewRepo(db), Projects: project.NewRepo(db), Orgs: org.NewRepo(db), Cloud: cloud.NewRepo(db)})
	if err := job.Prepare(ctx); err != nil {
		t.Fatal(err)
	}
	put := func(table, id string, doc pgdoc.M) {
		t.Helper()
		if err := db.C(table).Upsert(ctx, id, doc); err != nil {
			t.Fatal(err)
		}
	}
	put("externalService", "site", pgdoc.M{"type": "CLOUD", "config": pgdoc.M{"provider": "rustfs", "platformInstallationId": "one", "s3Endpoint": "https://s3.example.invalid"}})
	put("organization", "org", pgdoc.M{"billingProfileId": "parent"})
	for id, payer := range map[string]string{"direct": "own", "inherited": ""} {
		put("project", id, pgdoc.M{"billingProfileId": payer, "organizationId": "org", "services": []pgdoc.M{{"serviceId": "site"}}})
	}
	put("cloudResourceHistory", "history", pgdoc.M{"cloudResourceId": "old", "serviceId": "site", "projectId": "direct", "type": cloud.TypeBucket, "externalId": "sample", "createdAt": "2020-01-01T00:00:00Z", "deletedAt": "2020-01-11T00:00:00Z", "data": pgdoc.M{"storageBackend": "RUSTFS"}})
	put("cloudResource", "new", pgdoc.M{"serviceId": "site", "projectId": "inherited", "type": cloud.TypeBucket, "externalId": "sample", "createdAt": "2020-01-12T00:00:00Z", "data": pgdoc.M{"storageBackend": "RUSTFS"}})
	l, err := s3meter.ForProvider(ctx, db, "site")
	if err != nil {
		t.Fatal(err)
	}
	capture := func(month string, buckets int) []map[string]string {
		t.Helper()
		var out bytes.Buffer
		if _, err := l.CaptureOwners(ctx, month, &out); err != nil {
			t.Fatal(err)
		}
		var snapshot struct {
			Funding, Buckets []map[string]string
		}
		if err := json.Unmarshal(out.Bytes(), &snapshot); err != nil || len(snapshot.Buckets) != buckets || len(snapshot.Funding) != 2 || snapshot.Funding[0]["billingProfileId"] != "own" || snapshot.Funding[1]["billingProfileId"] != "parent" {
			t.Fatalf("invalid capture: %v %s", err, out.String())
		}
		if buckets == 2 && (snapshot.Buckets[0]["bucketResourceId"] != "new" || snapshot.Buckets[1]["bucketResourceId"] != "old") {
			t.Fatalf("missing retained generation: %s", out.String())
		}
		return snapshot.Funding
	}
	var out bytes.Buffer
	if _, err := l.CaptureOwners(ctx, "2099-01", &out); err == nil || out.Len() > 0 {
		t.Fatal("captured funding while billing moves were not tracked")
	}
	put("billingConfiguration", "cfg", pgdoc.M{"baseCurrency": "USD"})
	first := capture("2099-01", 0)
	move := func(table, id, payer string) {
		t.Helper()
		apply := job.MoveProject
		if table == "organization" {
			apply = job.MoveOrganization
		}
		if err := apply(ctx, id, func(tx context.Context) error {
			_, err := db.C(table).SetByID(tx, id, pgdoc.M{"billingProfileId": payer}, nil)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	move("organization", "org", "other")
	move("organization", "org", "parent")
	second := capture("2099-01", 0)
	if second[0]["organizationRevision"] != "-" || first[1]["organizationRevision"] == second[1]["organizationRevision"] {
		t.Fatal("organization round trip must affect inherited funding only")
	}
	move("project", "direct", "other")
	move("project", "direct", "own")
	third := capture("2020-01", 2)
	if second[0]["projectRevision"] == third[0]["projectRevision"] || second[1]["projectRevision"] != third[1]["projectRevision"] {
		t.Fatal("project round trip must affect its own funding only")
	}
}
