package billingjob

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
)

func TestRunnerCorrectionPageUsesOriginalUTCMonthAndRetries(t *testing.T) {
	jan := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	observed := jan.AddDate(0, 2, 0).Add(time.Minute)
	archive := jan.Add(-time.Second).In(time.FixedZone("fixture-east", 7*3600))
	mk := func(id string, archive, proof time.Time) cloud.RunnerCorrection {
		return cloud.RunnerCorrection{ID: id, Profile: "payer", Service: "compute", Archive: archive, Proof: proof}
	}
	old := mk("old-open", archive, jan.Add(-time.Nanosecond)) // committed near the prior cutoff
	late := mk("late", archive, observed)
	closed := mk("was-issued", archive.AddDate(0, -1, 0), observed)
	missing := mk("no-monthly-bill", archive.AddDate(0, -2, 0), observed)
	current := mk("still-current", observed, observed)
	future := mk("future-proof", archive, observed.Add(time.Nanosecond))
	foreign := mk("another-payer", archive, observed)
	foreign.Profile = "other"
	noService := mk("unavailable-service", archive, observed)
	noRate := mk("unavailable-rate", archive, observed)
	page := []cloud.RunnerCorrection{missing, closed, old, late, current, future, foreign, noService, noRate}
	transient := errors.New("fixture retry")
	if done, err := stageRunnerCorrectionPage(page, "payer", observed, func(c cloud.RunnerCorrection, _, _ time.Time) (bool, error) {
		if c.ID == late.ID {
			return false, transient
		}
		return true, nil
	}); !errors.Is(err, transient) || done != nil {
		t.Fatalf("failed page consumed evidence: %v, %v", done, err)
	}
	var staged []string
	done, err := stageRunnerCorrectionPage(page, "payer", observed, func(c cloud.RunnerCorrection, from, until time.Time) (bool, error) {
		if c.ID == closed.ID || c.ID == missing.ID {
			return true, nil // production: CanCorrectOpenBill refuses before any rating
		}
		if c.ID == noService.ID || c.ID == noRate.ID {
			return false, nil // production: defer and leave the evidence queued
		}
		if !from.Equal(jan.AddDate(0, -1, 0)) || !until.Equal(jan) || until.Location() != time.UTC {
			t.Fatalf("wrong invoice month: [%v, %v)", from, until)
		}
		staged = append(staged, c.ID)
		return true, nil
	})
	if err != nil || !slices.Equal(done, []string{missing.ID, closed.ID, old.ID, late.ID}) || !slices.Equal(staged, []string{old.ID, late.ID}) {
		t.Fatalf("done=%v staged=%v err=%v", done, staged, err)
	}
	// A later page contains only unconsumed work; none may be settled early,
	// even when the prior UTC month's batch has succeeded.
	page = slices.DeleteFunc(page, func(c cloud.RunnerCorrection) bool { return slices.Contains(done, c.ID) })
	retryAt := observed.Add(runnerCorrectionRetry)
	for i := range page {
		if page[i].ID == noService.ID || page[i].ID == noRate.ID {
			page[i].RetryAt = &retryAt
		}
	}
	if done, err := stageRunnerCorrectionPage(page, "payer", observed, func(cloud.RunnerCorrection, time.Time, time.Time) (bool, error) {
		t.Fatal("replay re-applied a settled, foreign or future receipt")
		return false, nil
	}); err != nil || len(done) != 0 {
		t.Fatalf("replay consumed %v: %v", done, err)
	}
	if done, err := stageRunnerCorrectionPage(page, "payer", retryAt, func(c cloud.RunnerCorrection, _, _ time.Time) (bool, error) {
		return c.ID == noService.ID || c.ID == noRate.ID, nil // dependencies recovered
	}); err != nil || !slices.Equal(done, []string{noService.ID, noRate.ID}) {
		t.Fatalf("deferred work did not recover: %v, %v", done, err)
	}
}

func TestRunnerCorrectionRetentionUsesTypedInvoiceLine(t *testing.T) {
	b := &pricing.Bill{Items: []pricing.BillItem{{ResourceID: "slot", ResourceType: "server"}}}
	if runnerCorrectionBilled(b, "slot") || runnerCorrectionBilled(nil, "slot") {
		t.Fatal("unpriced runner evidence could be dropped")
	}
	b.Items = append(b.Items, pricing.BillItem{ResourceID: "slot", ResourceType: "runner"})
	if !runnerCorrectionBilled(b, "slot") {
		t.Fatal("an existing runner line, even at a free rate, did not settle the receipt")
	}
}

func TestRunnerCorrectionRequiresExactProvenHistory(t *testing.T) {
	archive := time.Date(2026, 12, 31, 23, 59, 0, 0, time.UTC)
	proof := archive.Add(2 * time.Hour)
	from, until := monthBounds(archive)
	c := cloud.RunnerCorrection{ID: "runner-job-fixture", Profile: "payer", Service: "pve", Archive: archive, Proof: proof}
	h := cloud.History{ID: c.ID, ExternalID: c.ID, CloudResourceID: c.ID, ProjectID: "project", ServiceID: c.Service, Type: cloud.TypeRunnerJob, DeletedAt: &archive,
		Data: map[string]any{"billingProfileId": c.Profile, "lost": false, "verifiedMinutes": 2., "vcpus": 2., "ramMiB": 8192.,
			"clockId": strings.Repeat("a", 64), "startDelivery": "2", "endDelivery": "3", "runnerId": "4", "scaleSetId": "5", "repositoryId": "6", "conclusion": "failed",
			"start": archive.Add(-time.Minute).Format(time.RFC3339Nano), "finish": archive.Add(time.Minute).Format(time.RFC3339Nano), "evidenceRecordedAt": proof.Format(time.RFC3339Nano)}}
	if b := runnerCorrectionTotal(c, h, from, until, proof); b == nil || b.Values["vcpu_minutes"] != 4. || !b.CreatedAt.Equal(archive) {
		t.Fatalf("original proof not replayable: %+v", b)
	}
	for _, edit := range []func(*cloud.RunnerCorrection){
		func(c *cloud.RunnerCorrection) { c.ID += "-different" }, func(c *cloud.RunnerCorrection) { c.Service = "different" },
		func(c *cloud.RunnerCorrection) { c.Profile = "other" }, func(c *cloud.RunnerCorrection) { c.Archive = until }, func(c *cloud.RunnerCorrection) { c.Proof = archive },
	} {
		wrong := c
		edit(&wrong)
		if b := runnerCorrectionTotal(wrong, h, from, until, proof); b != nil {
			t.Fatalf("wrong receipt reached rating: %+v", wrong)
		}
	}
	if b := runnerCorrectionTotal(c, h, from, until, proof.Add(-time.Nanosecond)); b != nil {
		t.Fatal("future execution evidence applied early")
	}
	h.Data["lost"] = true
	if b := runnerCorrectionTotal(c, h, from, until, proof); b != nil {
		t.Fatal("LOST job projected")
	}
}
