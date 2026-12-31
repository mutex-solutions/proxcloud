package project

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/vault"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/pkg/auth"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

type metadataFixture struct{ *runtimeGateFixture }

func (m metadataFixture) WithVaultMetadata(_ context.Context, id, service, location, region string, read func(string, string) error) error {
	if id != m.target.installation || service != m.target.service || location != m.target.location || region != m.target.region {
		return vault.ErrIdentity
	}
	if err := m.step("site"); err != nil {
		return err
	}
	if err := read(m.in.Status.Vault.Workload.ClusterID, m.in.Status.Vault.SealID); err != nil {
		return err
	}
	return m.step("exit")
}

func TestVaultMetadataNoDataPlane(t *testing.T) {
	for _, mode := range []string{"ok", "INTENT", "site", "load", "inventory", "exit", "no fence", "missing", "foreign", "pending", "unsettled", "no revision", "changed namespace"} {
		t.Run(mode, func(t *testing.T) {
			v, g, o, f := runtimeFixture()
			if _, err := resolveVaultBinding(t.Context(), g, g, g.target, o, true); err != nil {
				t.Fatal(err)
			}
			g.events = nil
			g.fail = mode
			v.access = metadataFixture{g}
			switch mode {
			case "no fence":
				v.access = g
			case "foreign":
				g.row.Owner.Organization = "other"
			case "missing":
				g.row = vaultBindingRecord{}
			case "pending":
				g.row.Phase = vaultConfiguring
			}
			original := v.quota
			v.quota = func(ctx context.Context, id string, site vaultSite) (*vaultQuota, error) {
				q, err := original(ctx, id, site)
				if err != nil {
					return nil, err
				}
				q.InventoryRevision = pgdoc.NewID()
				q.Keys["private-key-name"] = vaultSlot{ID: pgdoc.NewID()}
				switch mode {
				case "unsettled":
					q.Secrets["private-path"] = vaultSlot{ID: pgdoc.NewID(), Pending: true}
				case "no revision":
					q.InventoryRevision = ""
				case "changed namespace":
					q.Binding.ID = "other"
				}
				q.save = func(context.Context, vaultLedger) error { t.Fatal("read wrote inventory"); return nil }
				return q, nil
			}
			q := vaultRequest{project: g.target.project, service: g.target.service, location: g.target.location, action: vaultMetadata}
			a := vaultAudit{event: audit.ClientUserEvent("customer", ""), service: q.service, attempt: pgdoc.NewID(), log: func(_ context.Context, ev audit.AuditEvent) error { return g.step(ev.Outcome) }}
			a.event.OrganizationID, a.event.ProjectID, a.event.Action = o.Organization, q.project, q.action
			answer, err := v.run(t.Context(), g.target, q, f, &a)
			if mode == "ok" {
				if answer == nil || err != nil || !slices.Equal(g.events, []string{"INTENT", "site", "load", "inventory", "exit"}) {
					t.Fatal("unexpected metadata sequence", g.events)
				}
				b, _ := json.Marshal(answer())
				if string(b) != `{"secretCount":1,"keyCount":1,"secretLimit":100,"keyLimit":10}` {
					t.Fatal("unexpected disclosure")
				}
			} else if answer != nil || err == nil {
				t.Fatal("unverified inventory returned")
			}
			for _, event := range g.events {
				if !slices.Contains([]string{"INTENT", "site", "load", "inventory", "exit"}, event) {
					t.Fatal("metadata touched data or credential plane")
				}
			}
		})
	}
}
func TestVaultMetadataBothPermissionsAndProvenance(t *testing.T) {
	_, _, _, f := runtimeFixture()
	for _, keys := range [][]string{{"*"}, {rbac.VaultRead}, {rbac.ProjectCloudResourceRead}, {rbac.VaultAdmin}, {rbac.ProjectCloudResourceRead, rbac.VaultRead}} {
		f.Patterns = keys
		if (vaultRights(f, vaultMetadata) == nil) != (len(keys) == 2) {
			t.Fatal("metadata did not require both rights")
		}
	}
	f.Project.Member = false
	f.Role = "CUSTOM"
	if vaultRights(f, vaultMetadata) != vault.ErrNotFound {
		t.Fatal("invisible project disclosed")
	}
	f.Project.Member = true
	f.Token = &httpx.ProjectToken{ProjectID: vaultProjectID, Level: "full", MembershipID: f.MembershipID}
	if vaultRights(f, vaultMetadata) == nil {
		t.Fatal("project bearer admitted")
	}
	rc := &httpx.RequestContext{Sub: "member", Issuer: "customer", Azp: "proxcloud-mcp", SSOScope: true, Audience: []string{"proxcloud-mcp"}}
	for _, action := range []string{vaultMetadata, vaultOverview, vaultPaths, vaultVersions, vaultKeys, vaultReveal, vaultEnable, vaultRemove, vaultAppList, vaultAppCreate, vaultAppRevoke, vaultWrite, vaultDecrypt, vaultEncrypt, vaultRotate, vaultCreate, vaultKeyConfig, vaultKeyDelete, vaultRestore, vaultDelete, vaultUndo, vaultDestroy, vaultForget} {
		if vaultCallerAllowed(auth.WithMCPDispatch(t.Context()), rc, action) {
			t.Fatal("generic dispatch accepted", action)
		}
	}
	for _, extra := range []string{"&path=orders/db", "&key=demo", "&serviceId=other", "&location=another", "&token=fixture", "&action=reveal", "&url=https://example.invalid"} {
		r := httptest.NewRequest("GET", "/?serviceId=store&location=site"+extra, nil)
		q := vaultRequest{project: vaultProjectID, action: vaultMetadata}
		if q.parse(r) == nil {
			t.Fatal("additional selector accepted")
		}
	}
}
