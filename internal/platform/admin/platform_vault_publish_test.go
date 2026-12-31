package admin

import (
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
)

func TestVaultPublishConfirmation(t *testing.T) {
	q := vaultPublishRequest{Rev: 3, Confirm: "PUBLISH pi-1234abcd"}
	if !q.valid("pi-1234abcd", false) || q.valid("pi-1234abcd", true) || q.valid("pi-1234abce", false) {
		t.Fatal("publish scope")
	}
	q.ProjectID = "aaaaaaaaaaaaaaaaaaaaaaaa"
	q.OrganizationID = "bbbbbbbbbbbbbbbbbbbbbbbb"
	q.Confirm = "ATTACH pi-1234abcd TO " + q.ProjectID
	if !q.valid("pi-1234abcd", true) || q.valid("pi-1234abcd", false) {
		t.Fatal("attach scope")
	}
	if !auditSkip("/api/v1/admin/platform/installations/pi-1234abcd/vault/publish") || !auditSkip("/api/v1/admin/platform/installations/pi-1234abcd/vault/attach") {
		t.Fatal("generic audit captured explicit action")
	}
	h := new(Handler)
	h.SetVaultRegistration(nil)
	if h.vaultRegistration != nil {
		t.Fatal("missing evidence enabled")
	}
}

// The examples in the operator guide are what an operator pastes.
func TestVaultGuidePayloads(t *testing.T) {
	const id = "pi-1234abcd"
	doc, err := os.ReadFile("../../../docs/managed-vault.md")
	if err != nil {
		t.Fatal(err)
	}
	strict := func(s string, v any) {
		t.Helper()
		d := json.NewDecoder(strings.NewReader(s))
		d.DisallowUnknownFields()
		if err := d.Decode(v); err != nil {
			t.Fatalf("guide payload: %v", err)
		}
	}
	blocks := regexp.MustCompile("(?s)```json\n(.*?)```").FindAllStringSubmatch(string(doc), -1)
	publish := regexp.MustCompile("`(\\{\"rev\"[^`]*)`").FindSubmatch(doc)
	if len(blocks) != 3 || publish == nil {
		t.Fatalf("guide has %d JSON blocks", len(blocks))
	}
	var prepare struct {
		Rev     int64                  `json:"rev"`
		Confirm string                 `json:"confirm"`
		Vault   platformlife.VaultSpec `json:"vault"`
	}
	strict(blocks[0][1], &prepare)
	if prepare.Rev < 1 || prepare.Confirm != "PREPARE FRESH VAULT "+id || !prepare.Vault.Enabled ||
		prepare.Vault.SnapshotBudgetGiB <= 6*prepare.Vault.SizeGiB { // four snapshots a day and two spare copies
		t.Fatal("prepare example is refused")
	}
	if _, ok := decodeVaultClaim(strings.NewReader(blocks[1][1]), id); !ok {
		t.Fatal("claim example is refused")
	}
	var attach, pub vaultPublishRequest
	strict(blocks[2][1], &attach)
	strict(string(publish[1]), &pub)
	if !attach.valid(id, true) || !pub.valid(id, false) {
		t.Fatal("publish or attach example is refused")
	}
}

func TestVaultAttachOnlyExactActiveProject(t *testing.T) {
	q := vaultPublishRequest{ProjectID: "aaaaaaaaaaaaaaaaaaaaaaaa", OrganizationID: "bbbbbbbbbbbbbbbbbbbbbbbb"}
	loc := func() map[string]any {
		return map[string]any{"serviceId": "loc", "provider": "proxmox", "region": "az"}
	}
	v := func() map[string]any { return map[string]any{"serviceId": "svc", "provider": "vault", "region": "az"} }
	for _, name := range []string{"new", "idempotent", "other project", "other owner", "disabled", "deleting", "no location", "wrong region", "duplicate location", "duplicate vault", "wrong kind", "malformed"} {
		t.Run(name, func(t *testing.T) {
			p := &project.Project{ID: q.ProjectID, OrganizationID: q.OrganizationID, Status: "ENABLED", Services: []any{loc()}}
			switch name {
			case "idempotent":
				p.Services = append(p.Services, v())
			case "other project":
				p.ID = "other"
			case "other owner":
				p.OrganizationID = "other"
			case "disabled":
				p.DisabledByOperator = true
			case "deleting":
				p.Status = "DELETED"
			case "no location":
				p.Services = nil
			case "wrong region":
				p.Services[0].(map[string]any)["region"] = "elsewhere"
			case "duplicate location":
				p.Services = append(p.Services, loc())
			case "duplicate vault":
				p.Services = append(p.Services, v(), v())
			case "wrong kind":
				v := v()
				v["provider"] = "registry"
				p.Services = append(p.Services, v)
			case "malformed":
				p.Services = append(p.Services, "bad")
			}
			add, err := vaultAttachmentChange(p, q, "svc", "loc", "az")
			if add != (name == "new") || (err == nil) != (name == "new" || name == "idempotent") {
				t.Fatal("ambiguous attachment admitted")
			}
		})
	}
	if (&platformlife.Installation{}).VaultReleaseMatches() {
		t.Fatal("draft or unpinned release admitted")
	}
}
