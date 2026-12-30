package admin

import (
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
	"testing"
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
