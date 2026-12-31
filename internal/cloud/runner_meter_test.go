package cloud

import (
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

func TestRunnerArchiveCorrection(t *testing.T) {
	decode := func(h History) History {
		t.Helper()
		body, id, err := pgdoc.Marshal(h)
		if err != nil {
			t.Fatal(err)
		}
		var out History
		if err := pgdoc.Unmarshal(body, id, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	archiveAt := time.Date(2026, time.December, 31, 23, 55, 0, 0, time.UTC)
	a := RunnerJobArchive{SlotID: "slot", PoolID: "pool", ProjectID: "project", ServiceID: "service", JobID: "job",
		RunID: 1<<55 + 1, At: archiveAt, Start: archiveAt.Add(-20 * time.Minute), VCPUs: 2, RAMMiB: 8192, VerifiedStart: true,
		ClockID: strings.Repeat("1", 64), StartDelivery: 21, RunnerID: 10, ScaleSetID: 9, InstallationID: 1}
	old := decode(a.history("original-payer"))
	a.EndDelivery, a.Conclusion = 22, "succeeded"
	a.At, a.Finish, a.Minutes = archiveAt.Add(20*time.Minute), archiveAt.Add(-time.Minute), 19
	fixed, err := a.correct(old)
	if err != nil || fixed == nil || !fixed.DeletedAt.Equal(archiveAt) || fixed.ID != old.ID || fixed.Data["billingProfileId"] != "original-payer" || fixed.Data["verifiedMinutes"] != 19 {
		t.Fatalf("correction = %+v, %v", fixed, err)
	}
	queued, err := runnerCorrectionOf(*fixed)
	if err != nil || queued == nil || queued.ID != old.ID || queued.Profile != "original-payer" || !queued.Archive.Equal(archiveAt) || !queued.Proof.Equal(a.At) {
		t.Fatalf("queue lost the original month/payer or correction proof: %+v, %v", queued, err)
	}
	fixedRow := decode(*fixed)
	a.Minutes = 20
	if got, err := a.correct(fixedRow); got != nil || err != nil {
		t.Fatalf("second correction = %+v, %v", got, err)
	}
	old.Data["lost"] = true
	if got, err := a.correct(old); got != nil || err != nil {
		t.Fatalf("LOST corrected = %+v, %v", got, err)
	}
	a.RunID++
	if _, err := a.correct(old); err == nil {
		t.Fatal("different job identity accepted")
	}
}

func TestRunnerClockClaimsAcrossPoolsAndRegistration(t *testing.T) {
	claimed := map[string]string{}
	claim := func(a RunnerJobArchive) bool {
		ok, err := claimRunnerClockKeys(a.clockClaims(), a.SlotID, func(k string) (string, bool, error) {
			v, ok := claimed[k]
			return v, ok, nil
		}, func(k, v string) error { claimed[k] = v; return nil })
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	a := RunnerJobArchive{ClockID: strings.Repeat("1", 64), RunID: 1, JobID: "job", RunnerID: 12, InstallationID: 1, SlotID: "a", PoolID: "pool-a"}
	if !claim(a) || !claim(a) || len(claimed) != 2 {
		t.Fatal("selection was not replay safe")
	}
	// The org/repository hash (ClockID) scopes the job claim, not a mutable slug.
	b := a
	b.SlotID, b.PoolID, b.RunnerID = "b", "pool-b", 13
	if claim(b) || len(claimed) != 2 {
		t.Fatal("cross-pool job duplicate or partial claim")
	}
	b.ClockID = strings.Repeat("2", 64) // another repository is a different job scope
	b.JobID, b.RunnerID = "other-job", a.RunnerID
	if claim(b) || len(claimed) != 2 {
		t.Fatal("one-job registration charged another interval")
	}
	b.RunnerID = 13
	if !claim(b) || len(claimed) != 4 {
		t.Fatal("independent runner job was refused")
	}
	c := a // another organization has its own runner 12
	c.SlotID, c.ClockID, c.InstallationID = "c", strings.Repeat("3", 64), 2
	if !claim(c) || len(claimed) != 6 {
		t.Fatal("the same runner number in another organization was refused")
	}
}
