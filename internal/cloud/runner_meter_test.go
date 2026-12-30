package cloud

import (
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
		RunID: 1<<55 + 1, At: archiveAt, Start: archiveAt.Add(-20 * time.Minute), VCPUs: 2, RAMMiB: 8192, VerifiedStart: true}
	old := decode(a.history("original-payer"))
	a.At, a.Finish, a.Minutes = archiveAt.Add(20*time.Minute), archiveAt.Add(-time.Minute), 19
	fixed, err := a.correct(old)
	if err != nil || fixed == nil || !fixed.DeletedAt.Equal(archiveAt) || fixed.ID != old.ID || fixed.Data["billingProfileId"] != "original-payer" || fixed.Data["verifiedMinutes"] != 19 {
		t.Fatalf("correction = %+v, %v", fixed, err)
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
