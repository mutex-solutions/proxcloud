package project

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/cloud/runners"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

func runnerEvidenceFixture(now time.Time) (runnerEvidenceDoc, string) {
	manifest := "sha256:" + strings.Repeat("4", 64)
	node := runnerNodeProof{Node: "pve1", ManagerVersion: "9.2.99", Store: "fast", StorageKind: "lvmthin", Manifest: manifest, Version: "202612301200", SmokeConfigDigest: strings.Repeat("5", 40), ConfigDigest: strings.Repeat("6", 40), Template: 9200}
	for _, id := range requiredRunnerGateCases {
		node.Gates = append(node.Gates, runnerGateProof{ID: id, Result: "pass", ReviewRef: "synthetic/fixture-1", MeasuredAt: now.Add(-time.Hour), ValidUntil: now.Add(time.Hour)})
	}
	site := runnerSiteProof{Nonce: strings.Repeat("ab", 32), Service: "pve-test", ProviderGeneration: strings.Repeat("1", 64), Cluster: strings.Repeat("2", 64), NetworkDigest: strings.Repeat("3", 64), PoolLimit: 8, SiteLimit: 16, MaxCreating: 2, AllowedOrganizations: []string{"org-test"}, Network: RunnerNetworkSettings{CIDR: "10.50.1.0/26", Gateway: "10.50.1.1", Resolver: "1.1.1.1", Deny: "8.8.4.0/24"}, Nodes: []runnerNodeProof{node}}
	return runnerEvidenceDoc{1, []runnerSiteProof{site}}, manifest
}

func TestRunnerEvidenceRequiresEveryCaseAndExactPin(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name string
		edit func(*runnerEvidenceDoc)
	}{
		{name: "synthetic qualified record"},
		{"missing case", func(e *runnerEvidenceDoc) { e.Sites[0].Nodes[0].Gates = e.Sites[0].Nodes[0].Gates[:2] }},
		{"duplicate case", func(e *runnerEvidenceDoc) { e.Sites[0].Nodes[0].Gates[1] = e.Sites[0].Nodes[0].Gates[0] }},
		{"historical S1 A-B only", func(e *runnerEvidenceDoc) { e.Sites[0].Nodes[0].Gates[3].Result = "partial" }},
		{"expired case", func(e *runnerEvidenceDoc) { e.Sites[0].Nodes[0].Gates[3].ValidUntil = now }},
		{"future case", func(e *runnerEvidenceDoc) { e.Sites[0].Nodes[0].Gates[3].MeasuredAt = now.Add(time.Minute) }},
		{"unsigned digest", func(e *runnerEvidenceDoc) { e.Sites[0].Nodes[0].Manifest = "sha256:" + strings.Repeat("9", 64) }},
		{"mutable image tag", func(e *runnerEvidenceDoc) { e.Sites[0].Nodes[0].Manifest = "latest" }},
		{"duplicate cluster", func(e *runnerEvidenceDoc) { y := e.Sites[0]; y.Service = "alias"; e.Sites = append(e.Sites, y) }},
		{"site over address capacity", func(e *runnerEvidenceDoc) { e.Sites[0].SiteLimit = 128 }},
		{"unapproved storage", func(e *runnerEvidenceDoc) { e.Sites[0].Nodes[0].StorageKind = "rbd" }},
		{"empty deny list", func(e *runnerEvidenceDoc) { e.Sites[0].Network.Deny = "" }},
		{"nonpublic resolver", func(e *runnerEvidenceDoc) { e.Sites[0].Network.Resolver = "10.50.1.5" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc, manifest := runnerEvidenceFixture(now)
			if tc.edit != nil {
				tc.edit(&doc)
			}
			payload, err := json.Marshal(doc)
			if err != nil {
				t.Fatal(err)
			}
			approved := map[string]bool{}
			for _, site := range doc.Sites {
				approved[runnerSiteCommitment(site)] = true
			}
			_, err = readRunnerEvidence(payload, approved, func(d string) bool { return d == manifest }, now)
			if (err == nil) != (tc.edit == nil) {
				t.Fatalf("unexpected admission: %v", err)
			}
		})
	}
}

func TestRunnerAdmissionShipsWithoutApprovalsAndMakesNoReads(t *testing.T) {
	doc, err := reviewedRunnerSiteConfig("/intentionally/missing/private/site.json", time.Now().UTC())
	if err != nil || len(doc.Sites) != 0 {
		t.Fatalf("release evidence not empty: %+v %v", doc, err)
	}
	var h Handler // any provider or database call would be an invalid nil dependency
	ready, err := h.ConfigureProductionRunnerSite(nil, "/intentionally/missing/private/site.json")
	if ready || err != nil || h.RunnerRuntimeConfigured() || h.runnerGate != nil {
		t.Fatalf("default runtime activated: %t %v", ready, err)
	}
	g := qualifiedRunnerSite{h: &h, proof: doc}
	a, err := g.ResolveRunner(t.Context(), "p", "pool", runners.Config{ServiceID: "pve-test"}, runners.Binding{Organization: "org-test"})
	if !errors.Is(err, runners.ErrBlocked) || a.VMQualified || a.SiteLimit != 0 {
		t.Fatalf("unexpected readiness %+v %v", a, err)
	}
}

func TestRunnerAdmissionPrivateCommitmentRejectsDriftAndExpiry(t *testing.T) {
	now := time.Now().UTC()
	doc, manifest := runnerEvidenceFixture(now)
	commitment := runnerSiteCommitment(doc.Sites[0])
	public, _ := json.Marshal(runnerCommitments{Schema: 1, Commitments: []string{commitment}})
	private, _ := json.Marshal(doc)
	path := filepath.Join(t.TempDir(), "site.json")
	if err := os.WriteFile(path, private, 0o600); err != nil {
		t.Fatal(err)
	}
	pin := func(d string) bool { return d == manifest }
	loaded, err := loadRunnerSiteConfig(public, path, pin, now)
	if err != nil || len(loaded.Sites) != 1 || !loaded.Sites[0].Nodes[0].valid(pin, now) {
		t.Fatalf("valid private commitment refused: %v", err)
	}
	if loaded.Sites[0].Nodes[0].valid(pin, now.Add(2*time.Hour)) {
		t.Fatal("loaded proof survived its runtime expiry")
	}
	if strings.Contains(string(public), doc.Sites[0].Service) || strings.Contains(string(public), doc.Sites[0].Network.CIDR) || strings.Contains(string(public), doc.Sites[0].Nonce) {
		t.Fatal("public commitment exposed private fields")
	}
	doc.Sites[0].AllowedOrganizations[0] = "other-org"
	changed, _ := json.Marshal(doc)
	if err := os.WriteFile(path, changed, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadRunnerSiteConfig(public, path, pin, now); !errors.Is(err, runners.ErrBlocked) {
		t.Fatalf("unreviewed private data accepted: %v", err)
	}
	if err := os.WriteFile(path, private, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadRunnerSiteConfig(public, path, pin, now); !errors.Is(err, runners.ErrBlocked) {
		t.Fatalf("publicly readable site input accepted: %v", err)
	}
}

func TestRunnerSiteRefusesProviderNetworkOverlap(t *testing.T) {
	doc, _ := runnerEvidenceFixture(time.Now())
	settings := doc.Sites[0].Network
	n := externalservice.PVENetwork{CIDRPool: "10.100.0.0/16", BlockedCIDRs: []string{"8.8.4.8/32"}}
	if !runnerProviderNetworks(n, settings) {
		t.Fatal("separate covered network rejected")
	}
	for _, edit := range []func(*externalservice.PVENetwork){
		func(n *externalservice.PVENetwork) { n.CIDRPool = "10.50.1.0/27" },
		func(n *externalservice.PVENetwork) { n.DefaultZone = pve.RunnerZone },
		func(n *externalservice.PVENetwork) { n.ApplyGuardOff = true },
		func(n *externalservice.PVENetwork) { n.BlockedCIDRs = []string{"8.8.5.0/24"} },
		func(n *externalservice.PVENetwork) {
			n.PublicNetworks = []externalservice.PVEPublicNetwork{{ID: "legacy"}}
		},
	} {
		bad := n
		edit(&bad)
		if runnerProviderNetworks(bad, settings) {
			t.Fatalf("accepted shared or unreadable network: %+v", bad)
		}
	}
}
