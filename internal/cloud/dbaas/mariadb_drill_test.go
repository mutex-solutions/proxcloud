package dbaas

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"testing"

	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// TestMariaDBDrillPortal is no test by itself: test/mariadb/drill.py (portal) runs it for one step at a time, so that the
// code of the portal and not a copy of it writes the secrets and the Application that the real operator gets.
func TestMariaDBDrillPortal(t *testing.T) {
	raw := os.Getenv("MARIADB_DRILL")
	if raw == "" {
		t.Skip("test/mariadb/drill.py runs this")
	}
	var in struct {
		Do, Kubeconfig, Project, Store, Bucket, Access, Secret string
		ID, Source                                             string
		Instances                                              int
	}
	if err := json.Unmarshal([]byte(raw), &in); err != nil {
		t.Fatal(err)
	}
	cfg := testConfig()
	cfg.Kubeconfig, cfg.ChartVersion, cfg.ZoneKey = in.Kubeconfig, "0.6.4", "kubernetes.io/hostname"
	cfg.Backup = BackupConfig{Endpoint: in.Store, Bucket: in.Bucket, PathStyle: true, AccessKey: in.Access, SecretKey: in.Secret}
	svc, err := New(cfg, "drill")
	if err != nil {
		t.Fatal(err)
	}
	svc.finalizeGrace = 0
	said := ""
	switch ctx := t.Context(); in.Do {
	case "create":
		spec := DatabaseSpec{ID: in.ID, DisplayName: in.ID, ProjectID: in.Project, Engine: EngineMariaDB, Version: "11.8",
			Replicas: in.Instances, CPU: 1, MemoryGiB: 1, StorageGiB: 2}
		if in.Source != "" { // as the create of the API does it
			spec.RestoreFrom = &RestoreSource{SourceID: in.Source}
			ok, cerr := svc.CheckRestoreSource(ctx, "drill", spec, "")
			if cerr != nil {
				t.Fatal(cerr)
			}
			if !ok {
				err = conflict("the source is refused")
				break
			}
			if spec.RestoreFrom.BackupName, spec.RestoreFrom.TargetTime, err = svc.MariaDBRestorePoint(ctx, in.Project, *spec.RestoreFrom); err != nil {
				break
			}
		}
		_, err = svc.CreateDatabase(ctx, spec)
	case "reset":
		said, err = svc.ResetPassword(ctx, in.Project, in.ID, EngineMariaDB)
	case "delete":
		err = svc.DeleteDatabase(ctx, in.Project, in.ID)
	case "sweep":
		_, err = svc.FinalizeAllOrphans(ctx)
	default:
		t.Fatalf("no step %q", in.Do)
	}
	var refused *httpx.HTTPError
	if errors.As(err, &refused) {
		said = fmt.Sprintf("%d %s", refused.Status, refused.Error())
	} else if err != nil {
		t.Fatal(err)
	}
	answer, _ := json.Marshal(map[string]any{"said": said, "refused": refused != nil})
	fmt.Printf("\nANSWER %s\n", answer)
}
