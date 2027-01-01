//go:build integration

package integration

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/s3meter"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/billing"
	"github.com/mutex-solutions/proxcloud/internal/platform/billingjob"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
)

const (
	s3Site  = "site"
	s3Month = "2026-01"
)

// s3Fixture is a native site with one managed S3 provider. Each payer has a project with a bucket, an OPEN January bill
// of 10 USD, and one GET of 500 payload bytes in the gateway ledger. A request costs 2 USD.
type s3Fixture struct {
	*sendFixture
	ledger *s3meter.Ledger
	events []s3meter.IndependentEvent
	bills  map[string]string
	now    time.Time // the issuer's clock
}

func newS3Fixture(t *testing.T, payers ...string) *s3Fixture {
	t.Helper()
	ctx := context.Background()
	f := &s3Fixture{sendFixture: newSendFixture(t), bills: map[string]string{}, now: time.Date(2026, 2, 1, 0, 30, 0, 0, time.UTC)}
	mustInsert(t, f.db, "externalService", pgdoc.M{"_id": s3Site, "type": "CLOUD", "config": pgdoc.M{
		"provider": "rustfs", "platformInstallationId": "p", "s3Endpoint": "https://s3.example.invalid"}})
	before := month(time.January).AddDate(0, -1, 0)
	mustInsert(t, f.db, "pricePlan", pricing.PricePlan{ID: "s3", Enabled: true, AccessMode: pricing.AccessScoped, ActiveSince: before,
		ServiceProviders: []pricing.PricePlanServiceProvider{{ServiceID: s3Site}}})
	price := func(attr, v string) pricing.PricePlanRulePrice {
		return pricing.PricePlanRulePrice{AttributeName: attr, Tiers: []pricing.PriceTier{{Value: dptr(v)}}}
	}
	mustInsert(t, f.db, "pricePlanRule", pricing.PricePlanRule{ID: "s3-rule", PricePlanID: "s3", TimeUnit: pricing.TimeUnitMonth, ResourceType: pricing.S3PeriodType,
		ApplyMethod: pricing.ApplyAddToTotal, Prices: []pricing.PricePlanRulePrice{price("requests_a", "0"), price("requests_b", "2"), price("payload_egress_gb", "0")}})
	for _, table := range []string{"organization", "savingsContract", "priceAdjustmentRule"} {
		if err := f.db.C(table).Ensure(ctx); err != nil {
			t.Fatal(err)
		}
	}
	var log strings.Builder
	for i, payer := range payers {
		mustInsert(t, f.db, "billingProfile", pgdoc.M{"_id": payer, "status": billing.StatusActive, "currency": "USD", "createdAt": before,
			"pricePlanConfig": pgdoc.M{"pricePlanIds": []string{"s3"}, "assignedSince": pgdoc.M{"s3": before}}})
		mustInsert(t, f.db, "project", pgdoc.M{"_id": "project-" + payer, "status": "ENABLED", "billingProfileId": payer, "services": []any{pgdoc.M{"serviceId": s3Site}}})
		bucket, err := cloud.NewRepo(f.db).Insert(ctx, &cloud.CloudResource{Type: cloud.TypeBucket, ServiceID: s3Site, ExternalID: "bucket-" + payer,
			ProjectID: "project-" + payer, CreatedAt: &before, Data: map[string]any{"storageBackend": "RUSTFS"}})
		if err != nil {
			t.Fatal(err)
		}
		f.bills[payer] = f.openBill(payer, month(time.January), "10")
		e := s3meter.IndependentEvent{ID: fmt.Sprintf("00000000-0000-4000-8000-%012d", i), Started: month(time.January).Add(time.Hour), Bucket: "bucket-" + payer,
			Generation: bucket.ID, Project: "project-" + payer, Payer: payer, Class: "B", GatewayGETBytes: new(int64), PayloadGETBytes: new(int64)}
		*e.GatewayGETBytes, *e.PayloadGETBytes = 600, 500
		f.events = append(f.events, e)
		log.WriteString(s3LogLine(e.ID, e.Bucket, e.Started))
	}
	var err error
	if f.ledger, err = s3meter.Open(ctx, f.db, s3Site); err != nil {
		t.Fatal(err)
	}
	f.replay(log.String())
	f.send.SetChargeBacklog(billingjob.WithS3Hold(f.db, func(context.Context, string, time.Time, time.Time) (bool, error) { return false, nil }))
	return f
}

func s3LogLine(id, bucket string, at time.Time) string {
	return fmt.Sprintf(`{"record":"s3_usage","version":1,"event_id":%q,"host":"s3.example.invalid","bucket":%q,"method":"GET","scope":"object","status":200,"bytes_sent":600,"started_at":%q}`,
		id, bucket, at.Format("02/Jan/2006:15:04:05 +0000")) + "\n"
}

func (f *s3Fixture) replay(log string) {
	f.t.Helper()
	if _, err := f.ledger.Replay(context.Background(), strings.NewReader(log)); err != nil {
		f.t.Fatal(err)
	}
}

// authorize stores the tariff as AuthorizeS3Tariff did before the month began; that one refuses a month in the past.
func (f *s3Fixture) authorize(payers ...string) {
	f.t.Helper()
	ctx := context.Background()
	_, rules, err := pricing.NewRepo(f.db).ChargeRules(ctx, []string{"s3"}, false, s3Site, pricing.TimeUnitMonth)
	if err != nil || len(rules) != 1 {
		f.t.Fatalf("rules %+v %v", rules, err)
	}
	digest, err := pricing.S3TariffDigest(rules[0])
	if err != nil {
		f.t.Fatal(err)
	}
	for _, payer := range payers {
		if _, err := f.db.Pool.Exec(ctx, `INSERT INTO s3_period_tariff(service_id,month,payer,plan,rule_digest,currency,authorized_at) VALUES($1,$2,$3,'s3',$4,'USD',$5)`,
			s3Site, s3Month, payer, digest, month(time.January).Add(-time.Hour)); err != nil {
			f.t.Fatal(err)
		}
	}
}

func (f *s3Fixture) seal() string {
	f.t.Helper()
	digest, err := f.trySeal()
	if err != nil {
		f.t.Fatal(err)
	}
	return digest
}

func (f *s3Fixture) trySeal() (string, error) {
	f.t.Helper()
	evidence, err := json.Marshal(s3meter.MonthEvidence{Version: 1, Provider: s3Site, Month: s3Month, Complete: true,
		CounterArchive: strings.Repeat("a", 64), OwnershipArchive: strings.Repeat("b", 64), Events: f.events})
	if err != nil {
		f.t.Fatal(err)
	}
	keys := map[string]ed25519.PrivateKey{"counters": ed25519.NewKeyFromSeed(bytes.Repeat([]byte{1}, 32)), "ownership": ed25519.NewKeyFromSeed(bytes.Repeat([]byte{2}, 32))}
	envelope := map[string]any{"evidence": json.RawMessage(evidence)}
	public := map[string]string{}
	for role, k := range keys {
		envelope[role+"Signature"] = ed25519.Sign(k, fmt.Appendf(nil, "proxcloud:s3-period:v1:%s:%x", role, sha256.Sum256(evidence)))
		public[role] = hex.EncodeToString(k.Public().(ed25519.PublicKey))
	}
	body, err := json.Marshal(envelope)
	if err != nil {
		f.t.Fatal(err)
	}
	p, err := f.ledger.Seal(context.Background(), bytes.NewReader(body), public["counters"], public["ownership"])
	return p.EvidenceSHA256, err
}

// issue runs the scheduled issuer and the one for a single profile, and checks what every payer's bill became.
func (f *s3Fixture) issue(want map[string]pricing.BillStatus) {
	f.t.Helper()
	ctx := context.Background()
	if _, err := f.send.SendAllBills(ctx, f.now); err != nil {
		f.t.Fatal(err)
	}
	for payer, status := range want {
		profile, err := f.repo.FindByID(ctx, payer)
		if err != nil {
			f.t.Fatal(err)
		}
		if _, err := f.send.SendBillForProfile(ctx, profile, f.now); err != nil {
			f.t.Fatal(err)
		}
		if b := f.bill(f.bills[payer]); b == nil || b.Status != status {
			f.t.Fatalf("bill of %s: %+v, want %s", payer, b, status)
		}
	}
}

func (f *s3Fixture) wantTotal(payer, total string, s3Items int) {
	f.t.Helper()
	b := f.bill(f.bills[payer])
	n := 0
	for _, it := range b.Items {
		if it.ResourceType == pricing.S3PeriodType {
			n++
		}
	}
	if got := b.CalculateTotalAmount(); n != s3Items || !got.Equal(decimal.RequireFromString(total)) {
		f.t.Fatalf("bill of %s: %s with %d S3 items, want %s with %d", payer, got, n, total, s3Items)
	}
}

// An invoice whose payer authorized a tariff waits for that month's period or the record that nothing is charged. No other
// invoice waits, also none of the same payer's other months.
func TestInvoiceWaitsForItsAuthorizedS3Period(t *testing.T) {
	ctx := context.Background()
	f := newS3Fixture(t, "charged", "waived", "unrelated")
	f.authorize("charged", "waived")
	december := f.openBill("charged", month(time.January).AddDate(0, -1, 0), "7")

	f.issue(map[string]pricing.BillStatus{"charged": pricing.BillStatusOpen, "waived": pricing.BillStatusOpen, "unrelated": pricing.BillStatusSent})
	if b := f.bill(december); b.Status != pricing.BillStatusSent {
		t.Fatalf("December bill of the same payer: %s", b.Status)
	}
	digest := f.seal()
	f.issue(map[string]pricing.BillStatus{"charged": pricing.BillStatusOpen, "waived": pricing.BillStatusOpen})

	if _, err := billingjob.PostS3Period(ctx, f.db, f.ledger, s3Month, digest, "charged", "s3"); err != nil {
		t.Fatal(err)
	}
	if err := billingjob.WaiveS3Period(ctx, f.db, s3Site, s3Month, "charged", "too late"); err == nil {
		t.Fatal("a posted period was recorded as no charge")
	}
	if err := billingjob.WaiveS3Period(ctx, f.db, s3Site, s3Month, "waived", " "); err == nil {
		t.Fatal("no charge without a reason")
	}
	if err := billingjob.WaiveS3Period(ctx, f.db, s3Site, s3Month, "unrelated", "never authorized"); err == nil {
		t.Fatal("no charge without an authorized tariff")
	}
	if err := billingjob.WaiveS3Period(ctx, f.db, s3Site, s3Month, "waived", "counter outage"); err != nil {
		t.Fatal(err)
	}
	if _, err := billingjob.PostS3Period(ctx, f.db, f.ledger, s3Month, digest, "waived", "s3"); err == nil || !strings.Contains(err.Error(), "no charge") {
		t.Fatalf("a period recorded as no charge was posted: %v", err)
	}
	f.issue(map[string]pricing.BillStatus{"charged": pricing.BillStatusSent, "waived": pricing.BillStatusSent})
	f.wantTotal("charged", "12", 1)
	f.wantTotal("waived", "10", 0)
	f.wantTotal("unrelated", "10", 0)
}

// An operator who sets the status of a bill by hand is held too, also when he moves the bill in the same save. Every other
// edit of it, and the issue of another payer's bill, goes through.
func TestBillIssuedByHandWaitsForItsS3Period(t *testing.T) {
	ctx := context.Background()
	f := newS3Fixture(t, "charged", "waived", "unrelated")
	f.authorize("charged", "waived")
	h := newAdminRouter(f.db, "test-iss", "test-cid", nil)
	put := func(payer, body string, want int) {
		t.Helper()
		if w := doAdmin(h, billingConfigOperator, http.MethodPut, "/admin/bill/"+f.bills[payer], body); w.Code != want {
			t.Fatalf("%s %s: %d %s, want %d", payer, body, w.Code, w.Body, want)
		}
	}
	for _, body := range []string{
		`{"status":"SENT","invoiceCurrency":"USD","billingProfileId":"charged"}`,
		`{"status":"PAID","invoiceCurrency":"USD","billingProfileId":"charged"}`,
		`{"status":"SENT","invoiceCurrency":"USD","billingProfileId":"unrelated"}`,
		`{"status":"OPEN","invoiceCurrency":"USD","billingProfileId":"unrelated"}`,
		`{"status":"OPEN","invoiceCurrency":"USD"}`,
	} {
		put("charged", body, http.StatusConflict)
		if b := f.bill(f.bills["charged"]); b.Status != pricing.BillStatusOpen || b.BillingProfileID != "charged" {
			t.Fatalf("after the refusal of %s: %+v", body, b)
		}
	}
	put("charged", `{"status":"OPEN","invoiceCurrency":"USD","invoiceGatewayId":"gw","billingProfileId":"charged"}`, http.StatusOK)
	put("unrelated", `{"status":"OPEN","invoiceCurrency":"USD","billingProfileId":"charged"}`, http.StatusConflict)
	put("unrelated", `{"status":"SENT","invoiceCurrency":"USD","billingProfileId":"unrelated"}`, http.StatusOK)

	if _, err := billingjob.PostS3Period(ctx, f.db, f.ledger, s3Month, f.seal(), "charged", "s3"); err != nil {
		t.Fatal(err)
	}
	if err := billingjob.WaiveS3Period(ctx, f.db, s3Site, s3Month, "waived", "no usage"); err != nil {
		t.Fatal(err)
	}
	// The posted charge stays with the payer of the receipt, before and after the bill is issued.
	for _, status := range []string{"OPEN", "SENT"} {
		put("charged", `{"status":"`+status+`","invoiceCurrency":"USD","billingProfileId":"unrelated"}`, http.StatusConflict)
		put("charged", `{"status":"`+status+`","invoiceCurrency":"USD"}`, http.StatusConflict)
		put("charged", `{"status":"`+status+`","invoiceCurrency":"USD","billingProfileId":"charged"}`, http.StatusOK)
	}
	put("waived", `{"status":"OPEN","invoiceCurrency":"USD","billingProfileId":"unrelated"}`, http.StatusOK)
	put("waived", `{"status":"PAID","invoiceCurrency":"USD","billingProfileId":"waived"}`, http.StatusOK)
	f.wantTotal("charged", "12", 1)
	if b := f.bill(f.bills["charged"]); b.BillingProfileID != "charged" || b.Status != pricing.BillStatusSent {
		t.Fatalf("the posted bill: %+v", b)
	}
}

// Two edits of one bill at the same moment: the one that waited holds the lock of a customer the bill has left.
func TestBillEditAfterItMovedIsRefused(t *testing.T) {
	ctx := context.Background()
	f := newS3Fixture(t, "first", "second")
	h := newAdminRouter(f.db, "test-iss", "test-cid", nil)
	code := make(chan int, 1)
	err := f.repo.WithProfileLock(ctx, "first", func(tx context.Context) error {
		go func() {
			code <- doAdmin(h, billingConfigOperator, http.MethodPut, "/admin/bill/"+f.bills["first"], `{"status":"OPEN","invoiceCurrency":"USD","billingProfileId":"first"}`).Code
		}()
		for n, end := 0, time.Now().Add(20*time.Second); n == 0; time.Sleep(10 * time.Millisecond) {
			if err := f.db.Pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock'`).Scan(&n); err != nil || time.Now().After(end) {
				return fmt.Errorf("the edit does not wait for the profile lock: %v", err)
			}
		}
		_, err := f.db.C("bill").SetByID(tx, f.bills["first"], pgdoc.M{"billingProfileId": "second"}, nil)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := <-code; got != http.StatusConflict {
		t.Fatalf("the late edit: %d, want 409", got)
	}
	if b := f.bill(f.bills["first"]); b.BillingProfileID != "second" {
		t.Fatalf("the late edit took the move back: %+v", b)
	}
}

// The hold of a tariff that an older s3-meter stored, before the settlement columns existed.
func TestInvoiceWaitsOnTheOlderS3Tables(t *testing.T) {
	ctx := context.Background()
	f := newS3Fixture(t, "charged")
	f.authorize("charged")
	if _, err := f.db.Pool.Exec(ctx, `ALTER TABLE s3_period_tariff DROP COLUMN approved_evidence, DROP COLUMN no_charge_reason`); err != nil {
		t.Fatal(err)
	}
	f.issue(map[string]pricing.BillStatus{"charged": pricing.BillStatusOpen})
	if n, err := billingjob.PostApprovedS3Periods(ctx, f.db); err != nil || n != 0 {
		t.Fatalf("posted %d %v", n, err)
	}
	if err := billingjob.WaiveS3Period(ctx, f.db, s3Site, s3Month, "charged", "no usage"); err != nil {
		t.Fatal(err)
	}
	f.issue(map[string]pricing.BillStatus{"charged": pricing.BillStatusSent})
}

// The worker charges what the operator approved, once, and nothing that is only sealed. A request that reaches the ledger
// after the seal is not charged and does not hold the invoice.
func TestApprovedS3PeriodsArePostedOnce(t *testing.T) {
	ctx := context.Background()
	f := newS3Fixture(t, "approved", "sealed")
	f.authorize("approved", "sealed")
	if err := billingjob.ApproveS3Period(ctx, f.db, s3Site, s3Month, strings.Repeat("c", 64), "approved", "s3"); err == nil {
		t.Fatal("approved a month that is not sealed")
	}
	digest := f.seal()
	if err := billingjob.ApproveS3Period(ctx, f.db, s3Site, s3Month, strings.Repeat("c", 64), "approved", "s3"); err == nil {
		t.Fatal("approved other evidence than the sealed one")
	}
	if err := billingjob.ApproveS3Period(ctx, f.db, s3Site, s3Month, digest, "approved", "other"); err == nil {
		t.Fatal("approved another plan")
	}
	if err := billingjob.ApproveS3Period(ctx, f.db, s3Site, s3Month, digest, "approved", "s3"); err != nil {
		t.Fatal(err)
	}

	f.replay(s3LogLine("00000000-0000-4000-8000-000000000099", "bucket-approved", month(time.January).Add(2*time.Hour)))
	for i, want := range []int{1, 0} {
		if n, err := billingjob.PostApprovedS3Periods(ctx, f.db); err != nil || n != want {
			t.Fatalf("run %d: posted %d %v, want %d", i+1, n, err, want)
		}
		f.wantTotal("approved", "12", 1)
		f.wantTotal("sealed", "10", 0)
	}
	all, err := billingjob.S3Settlements(ctx, f.db, s3Site, "", "")
	if err != nil || len(all) != 2 || all[0].BillID != f.bills["approved"] || all[0].HoldsInvoice || all[1].BillID != "" || !all[1].HoldsInvoice {
		t.Fatalf("settlements %+v %v", all, err)
	}
	f.issue(map[string]pricing.BillStatus{"approved": pricing.BillStatusSent, "sealed": pricing.BillStatusOpen})
}

// Until a payer is charged, newly signed evidence replaces the seal. An approval of the earlier evidence charges nothing.
func TestS3MonthIsSealedAgainUntilItIsPosted(t *testing.T) {
	ctx := context.Background()
	f := newS3Fixture(t, "payer")
	f.authorize("payer")
	first := f.seal()
	if err := billingjob.ApproveS3Period(ctx, f.db, s3Site, s3Month, first, "payer", "s3"); err != nil {
		t.Fatal(err)
	}
	late := f.events[0]
	late.ID, late.Started = "00000000-0000-4000-8000-000000000099", late.Started.Add(time.Hour)
	f.replay(s3LogLine(late.ID, late.Bucket, late.Started))
	f.events = append(f.events, late)
	second := f.seal()
	if again := f.seal(); second == first || again != second {
		t.Fatalf("seals %s %s %s", first, second, again)
	}
	if n, err := billingjob.PostApprovedS3Periods(ctx, f.db); n != 0 || err == nil || !strings.Contains(err.Error(), "seal digest differs") {
		t.Fatalf("the earlier approval posted %d %v", n, err)
	}
	if _, err := billingjob.PostS3Period(ctx, f.db, f.ledger, s3Month, second, "payer", "s3"); err != nil {
		t.Fatal(err)
	}
	f.wantTotal("payer", "14", 1)
	late.ID = "00000000-0000-4000-8000-000000000100"
	f.replay(s3LogLine(late.ID, late.Bucket, late.Started))
	f.events = append(f.events, late)
	if _, err := f.trySeal(); err == nil || !strings.Contains(err.Error(), "already posted") {
		t.Fatalf("replaced the evidence of a posted month: %v", err)
	}
	if id, err := billingjob.PostS3Period(ctx, f.db, f.ledger, s3Month, second, "payer", "s3"); err != nil || id != f.bills["payer"] {
		t.Fatalf("retry %s %v", id, err)
	}
	f.wantTotal("payer", "14", 1)
}

// The signed ownership names who pays for the month. What happens to the project or its payer afterwards does not take the
// charge away, does not move it, and does not hold the payer's other projects.
func TestS3PeriodIsPostedAfterTheProjectChanged(t *testing.T) {
	ctx := context.Background()
	f := newS3Fixture(t, "disabled", "deleted", "moved", "suspended")
	f.authorize("disabled", "deleted", "moved", "suspended")
	digest := f.seal()
	set := func(table, id string, fields pgdoc.M) {
		t.Helper()
		if ok, err := f.db.C(table).SetByID(ctx, id, fields, nil); err != nil || !ok {
			t.Fatalf("%s %s: %v %v", table, id, ok, err)
		}
	}
	set("project", "project-disabled", pgdoc.M{"status": "DISABLED", "billingStoppedAt": month(time.January).Add(48 * time.Hour)})
	set("project", "project-moved", pgdoc.M{"billingProfileId": "suspended", "services": []any{}})
	set("billingProfile", "suspended", pgdoc.M{"status": billing.StatusSuspended})
	if _, err := f.db.Pool.Exec(ctx, `DELETE FROM project WHERE id='project-deleted'`); err != nil {
		t.Fatal(err)
	}
	for payer, bill := range f.bills {
		if id, err := billingjob.PostS3Period(ctx, f.db, f.ledger, s3Month, digest, payer, "s3"); err != nil || id != bill {
			t.Fatalf("%s: %s %v", payer, id, err)
		}
		f.wantTotal(payer, "12", 1)
	}
}

// A request in the second in which its bucket was created has no proven owner. The month is sealed with it, unbilled. The
// seal and the comparison also take a month of more requests than an earlier limit of 50,000 allowed.
func TestS3MonthWithManyRequestsAndOneWithoutOwner(t *testing.T) {
	ctx := context.Background()
	f := newS3Fixture(t, "payer")
	f.authorize("payer")
	const more = 60_000
	at := month(time.January).Add(2 * time.Hour)
	if _, err := f.db.Pool.Exec(ctx, `INSERT INTO s3_gateway_usage(event_id,service_id,host,bucket,started_at,method,scope,status,bytes_sent,resource_id,project_id)
		SELECT ('00000000-0000-4000-9000-'||lpad(n::text,12,'0'))::uuid,$1,'s3.example.invalid','bucket-payer',$2,'GET','object',200,600,$3,'project-payer' FROM generate_series(1,$4::int) n`,
		s3Site, at, f.events[0].Generation, more); err != nil {
		t.Fatal(err)
	}
	for n := 1; n <= more; n++ {
		e := f.events[0]
		e.ID, e.Started = fmt.Sprintf("00000000-0000-4000-9000-%012d", n), at
		f.events = append(f.events, e)
	}
	created := at.Add(300 * time.Millisecond)
	if _, err := cloud.NewRepo(f.db).Insert(ctx, &cloud.CloudResource{Type: cloud.TypeBucket, ServiceID: s3Site, ExternalID: "new-bucket",
		ProjectID: "project-payer", CreatedAt: &created, Data: map[string]any{"storageBackend": "RUSTFS"}}); err != nil {
		t.Fatal(err)
	}
	e := f.events[0]
	e.ID, e.Bucket, e.Started = "00000000-0000-4000-a000-000000000000", "new-bucket", at
	f.replay(s3LogLine(e.ID, e.Bucket, e.Started))
	f.events = append(f.events, e)
	if _, err := f.trySeal(); err == nil || !strings.Contains(err.Error(), e.ID) {
		t.Fatalf("an owner that the ledger does not know: %v", err)
	}
	last := &f.events[len(f.events)-1]
	last.Generation, last.Project, last.Payer = "", "", ""
	draft, err := json.Marshal(s3meter.MonthEvidence{Version: 1, Provider: s3Site, Month: s3Month,
		CounterArchive: strings.Repeat("a", 64), OwnershipArchive: strings.Repeat("b", 64), Events: f.events})
	if err != nil {
		t.Fatal(err)
	}
	if r, err := f.ledger.CheckDraft(ctx, s3Month, bytes.NewReader(draft)); err != nil || !r.LedgerFieldsMatch || r.MatchedEvents != more+2 || r.Unbilled != 1 {
		t.Fatalf("check %+v %v", r, err)
	}
	if _, err := billingjob.PostS3Period(ctx, f.db, f.ledger, s3Month, f.seal(), "payer", "s3"); err != nil {
		t.Fatal(err)
	}
	f.wantTotal("payer", "120012", 1) // 10 and 2 for each of the 60,001 requests with an owner
}

// The evidence is in byte order of the event IDs. Danish sorts "aa" after every other letter, and the ledger must not.
func TestS3MonthOnADatabaseWithAnotherCollation(t *testing.T) {
	ctx := context.Background()
	db := freshPG(t, `TEMPLATE template0 LOCALE_PROVIDER icu ICU_LOCALE 'da-DK'`)
	var danish bool
	if err := db.Pool.QueryRow(ctx, `SELECT 'aa' > 'bb'`).Scan(&danish); err != nil || !danish {
		t.Fatalf("the database does not sort as Danish: %v", err)
	}
	mustInsert(t, db, "externalService", pgdoc.M{"_id": s3Site, "type": "CLOUD", "config": pgdoc.M{
		"provider": "rustfs", "platformInstallationId": "p", "s3Endpoint": "https://s3.example.invalid"}})
	ledger, err := s3meter.Open(ctx, db, s3Site)
	if err != nil {
		t.Fatal(err)
	}
	f := &s3Fixture{sendFixture: &sendFixture{t: t, db: db}, ledger: ledger}
	for _, id := range []string{"aa000000-0000-4000-8000-000000000000", "bb000000-0000-4000-8000-000000000000"} {
		e := s3meter.IndependentEvent{ID: id, Started: month(time.January).Add(time.Hour), Bucket: "bucket",
			Generation: "generation", Project: "project", Payer: "payer", Class: "B", GatewayGETBytes: new(int64), PayloadGETBytes: new(int64)}
		*e.GatewayGETBytes, *e.PayloadGETBytes = 600, 500
		f.events = append(f.events, e)
		if _, err := db.Pool.Exec(ctx, `INSERT INTO s3_gateway_usage(event_id,service_id,host,bucket,started_at,method,scope,status,bytes_sent,resource_id,project_id)
			VALUES($1,$2,'s3.example.invalid',$3,$4,'GET','object',200,600,$5,$6)`, id, s3Site, e.Bucket, e.Started, e.Generation, e.Project); err != nil {
			t.Fatal(err)
		}
	}
	f.seal()
}

// The rate is one the payer could know: a tariff authorized when the month had begun is refused, whoever asks.
func TestS3PeriodNeedsATariffFromBeforeTheMonth(t *testing.T) {
	ctx := context.Background()
	f := newS3Fixture(t, "payer")
	f.authorize("payer")
	digest := f.seal()
	authorizedAt := func(at time.Time) {
		t.Helper()
		if _, err := f.db.Pool.Exec(ctx, `UPDATE s3_period_tariff SET authorized_at=$1`, at); err != nil {
			t.Fatal(err)
		}
	}
	for _, at := range []time.Time{month(time.January), month(time.January).Add(time.Hour)} {
		authorizedAt(at)
		if _, err := billingjob.PostS3Period(ctx, f.db, f.ledger, s3Month, digest, "payer", "s3"); err == nil || !strings.Contains(err.Error(), "backdated") {
			t.Errorf("authorized at %s: %v", at, err)
		}
		f.wantTotal("payer", "10", 0)
	}
	authorizedAt(month(time.January).Add(-time.Second))
	if _, err := billingjob.PostS3Period(ctx, f.db, f.ledger, s3Month, digest, "payer", "s3"); err != nil {
		t.Fatal(err)
	}
	f.wantTotal("payer", "12", 1)
}

// A payer who is not active yet owes nothing: their period is not posted, and it is once they are.
func TestS3PeriodIsNotPostedToANewProfile(t *testing.T) {
	ctx := context.Background()
	f := newS3Fixture(t, "payer")
	f.authorize("payer")
	digest := f.seal()
	for _, c := range []struct {
		status string
		total  string
		items  int
	}{{billing.StatusNew, "10", 0}, {billing.StatusActive, "12", 1}} {
		if _, err := f.db.C("billingProfile").SetByID(ctx, "payer", pgdoc.M{"status": c.status}, nil); err != nil {
			t.Fatal(err)
		}
		if _, err := billingjob.PostS3Period(ctx, f.db, f.ledger, s3Month, digest, "payer", "s3"); (err == nil) != (c.items == 1) {
			t.Errorf("%s: %v", c.status, err)
		}
		f.wantTotal("payer", c.total, c.items)
	}
}
