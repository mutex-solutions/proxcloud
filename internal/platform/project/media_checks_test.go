package project

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/media"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

func mediaSite(edit func(cfg, m map[string]any)) *externalservice.ExternalService {
	m := map[string]any{"storage": "media", "stagingGiB": 20}
	cfg := map[string]any{"provider": "proxmox", "media": m, "defaultStorageProfile": "std",
		"storageProfiles": map[string]any{"std": map[string]any{"storages": map[string]any{"*": "disk"}}}}
	if edit != nil {
		edit(cfg, m)
	}
	return &externalservice.ExternalService{ID: "svc", Config: cfg}
}

// mediaSiteClient answers for one online node and one offline one, and fails the test on any write.
func mediaSiteClient(t *testing.T) *pve.Client {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("the check wrote: %s %s", r.Method, r.URL.Path)
		}
		data := map[string]string{
			"/nodes":                            `[{"node":"pve1","status":"online"},{"node":"pve2","status":"offline"}]`,
			"/nodes/pve1/version":               `{"version":"9.9.9","release":"9.9","repoid":"unknown"}`,
			"/nodes/pve1/storage":               `[{"storage":"media","content":"iso","active":1,"enabled":1}]`,
			"/nodes/pve1/storage/media/content": `[{"volid":"media:iso/pc-a-1.iso","content":"iso","size":5},{"volid":"media:iso/stray.iso","content":"iso","size":7}]`,
			"/storage":                          `[{"storage":"disk","type":"zfspool","content":"images"},{"storage":"media","type":"dir","content":"iso","path":"/m","nodes":"pve1"}]`,
			"/cluster/resources":                `[{"type":"storage","storage":"disk","node":"pve1","status":"available","maxdisk":100}]`,
		}[strings.TrimPrefix(r.URL.Path, "/api2/json")]
		if data == "" {
			t.Errorf("unexpected read %s", r.URL.Path)
		}
		fmt.Fprintf(w, `{"data":%s}`, data)
	}))
	t.Cleanup(s.Close)
	c, err := pve.New(pve.Config{APIURL: s.URL, TokenID: "u@pve!t", Secret: "s"})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestMediaInstallCheckNamesEveryMissingCondition(t *testing.T) {
	for _, boot := range []bool{true, false} {
		got := mediaInstallCheck(t.Context(), mediaSiteClient(t), mediaSite(func(cfg, _ map[string]any) {
			cfg["storageProfiles"].(map[string]any)["std"].(map[string]any)["bootDisk"] = boot
		}), "media")
		if got.ID != "media-install" || got.Status != "fail" || !strings.Contains(got.Message, "S6") || !strings.Contains(got.Message, "S4") ||
			!strings.Contains(got.Message, "pve2: node is not online") || strings.Contains(got.Message, "boot disk") == boot {
			t.Errorf("boot disks %v: %+v", boot, got)
		}
	}
}

func TestMediaSourceChecksSayWhatIsMissing(t *testing.T) {
	private, open := t.TempDir(), t.TempDir()
	if err := os.Chmod(private, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(open, 0755); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		dir  string
		edit func(cfg, m map[string]any)
		want string
	}{
		{"", nil, "api.isoStaging.existingClaim"},
		{open, nil, "0700"},
		{private, func(_, m map[string]any) { delete(m, "stagingGiB") }, "config.media.stagingGiB"},
	} {
		h := &Handler{mediaDir: tt.dir}
		got := h.mediaSourceChecks(t.Context(), mediaSite(func(cfg, m map[string]any) {
			m["upload"] = false
			if tt.edit != nil {
				tt.edit(cfg, m)
			}
		}))
		if len(got) != 3 || got[0].Status != "fail" || !strings.Contains(got[0].Message, tt.want) || got[1].Status != "fail" ||
			got[2].Status != "ok" || !strings.Contains(got[2].Message, "turned off") {
			t.Errorf("%q: %+v", tt.want, got)
		}
	}
	if left, err := os.ReadDir(private); err != nil || len(left) != 0 {
		t.Fatalf("the check wrote to the staging directory: %v %v", left, err)
	}
}

func TestUntrackedMedia(t *testing.T) {
	files := []pve.StorageContent{{VolID: "media:iso/pc-a-1.iso"}, {VolID: "media:iso/pc-b-2.iso"}, {VolID: "media:iso/stray.iso", Size: 7}}
	rows := []media.Row{{Volume: "media:iso/pc-a-1.iso"}, {State: media.Checking, Attempts: []media.Attempt{{Storage: "media", Name: "pc-b-2.iso"}}},
		{Attempts: []media.Attempt{{Storage: "other", Name: "stray.iso"}}}} // the same name on another store is another file
	if got := untrackedMedia(files, rows); len(got) != 1 || got[0] != "media:iso/stray.iso (7 bytes)" {
		t.Fatalf("%v", got)
	}
}
