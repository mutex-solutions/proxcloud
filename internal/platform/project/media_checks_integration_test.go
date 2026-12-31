//go:build integration

package project

import (
	"os"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/media"
)

func TestMediaChecksReadTheJournalAndStaging(t *testing.T) {
	db, _ := serverJobDB(t.Context(), t, nil)
	repo, dir := media.NewRepo(db), t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	h := &Handler{mediaUploadEnabled: true}
	h.SetPVEMedia(repo, dir)
	// Another provider's record of the same storage counts too, and its staging holds share the budget.
	row := media.Row{ID: "a", ServiceID: "other", State: media.Checking, StagingBytes: 15 << 30, Attempts: []media.Attempt{{Storage: "media", Name: "pc-a-1.iso"}}}
	if err := repo.Insert(t.Context(), &row); err != nil {
		t.Fatal(err)
	}
	c, es := mediaSiteClient(t), mediaSite(nil)
	got := map[string]MediaCheck{}
	for _, r := range h.MediaChecks(t.Context(), c, es) {
		got[r.ID] = r
	}
	if r := got["media-files"]; r.Status != "warn" || !strings.Contains(r.Message, "stray.iso") || strings.Contains(r.Message, "pc-a-1.iso") {
		t.Errorf("%+v", r)
	}
	if r := got["media-staging"]; r.Status != "warn" || !strings.Contains(r.Message, "hold 15 GiB") {
		t.Errorf("%+v", r)
	}
	for _, id := range []string{"media-url", "media-upload"} {
		if r := got[id]; r.Status != "ok" {
			t.Errorf("%+v", r)
		}
	}
	if rows, err := repo.List(t.Context(), nil); err != nil || len(rows) != 1 || rows[0].State != media.Checking {
		t.Fatalf("the check changed the journal: %+v %v", rows, err)
	}
}
