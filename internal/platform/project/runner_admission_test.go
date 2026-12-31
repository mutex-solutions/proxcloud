package project

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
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
		{"unknown network mode", func(e *runnerEvidenceDoc) {
			e.Sites[0].Nodes[0].NetworkGates = []runnerGateProof{{ID: "S4(project)"}}
		}},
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

// A record that ended, or is not approved yet, closes its own provider only. Its renewal in the same file counts.
func TestRunnerEvidenceRefusesOneProviderAlone(t *testing.T) {
	now := time.Now().UTC()
	doc, manifest := runnerEvidenceFixture(now)
	ended := doc.Sites[0]
	ended.Service, ended.Cluster, ended.Nodes = "pve-old", strings.Repeat("7", 64), slices.Clone(ended.Nodes)
	ended.Nodes[0].Gates = slices.Clone(ended.Nodes[0].Gates)
	ended.Nodes[0].Gates[0].ValidUntil = now
	fresh := doc.Sites[0]
	fresh.Service, fresh.Cluster = "pve-new", strings.Repeat("8", 64)
	doc.Sites = []runnerSiteProof{ended, fresh, doc.Sites[0]}
	approved := map[string]bool{runnerSiteCommitment(ended): true, runnerSiteCommitment(doc.Sites[2]): true}
	read := func() []string {
		t.Helper()
		raw, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		got, err := readRunnerEvidence(raw, approved, func(d string) bool { return d == manifest }, now)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, s := range got.Sites {
			names = append(names, s.Service)
		}
		return names
	}
	if got := read(); !slices.Equal(got, []string{"pve-test"}) {
		t.Fatalf("admitted %v", got)
	}
	renewed := fresh
	renewed.Service, renewed.Cluster = ended.Service, ended.Cluster
	approved[runnerSiteCommitment(renewed)] = true
	doc.Sites = append(doc.Sites, renewed)
	if got := read(); !slices.Equal(got, []string{"pve-test", "pve-old"}) {
		t.Fatalf("admitted after the renewal %v", got)
	}
}

func TestRunnerAdmissionShipsWithoutApprovalsAndMakesNoReads(t *testing.T) {
	approvals, err := LoadRunnerApprovals("")
	if err != nil || approvals.ImageApproved("") || approvals.ImageApproved("sha256:"+strings.Repeat("4", 64)) {
		t.Fatalf("release approves an image: %v", err)
	}
	doc, err := loadRunnerSiteConfig(approvals, "/intentionally/missing/private/site.json", time.Now().UTC())
	if err != nil || len(doc.Sites) != 0 {
		t.Fatalf("release evidence not empty: %+v %v", doc, err)
	}
	var h Handler // any provider or database call would be an invalid nil dependency
	ready, err := h.ConfigureProductionRunnerSite(nil, approvals, "/intentionally/missing/private/site.json")
	if ready || err != nil || h.RunnerRuntimeConfigured() || h.runnerGate != nil {
		t.Fatalf("default runtime activated: %t %v", ready, err)
	}
	g := qualifiedRunnerSite{h: &h, proof: doc}
	a, err := g.ResolveRunner(t.Context(), "p", "pool", runners.Config{ServiceID: "pve-test"}, runners.Binding{Organization: "org-test"})
	if !errors.Is(err, runners.ErrBlocked) || !strings.Contains(err.Error(), "no reviewed site for this provider") || a.VMQualified || a.SiteLimit != 0 {
		t.Fatalf("unexpected readiness %+v %v", a, err)
	}
}

// The requests of the operator guide are what the routes accept, and its approvals example is a valid file.
func TestRunnerGuideExamples(t *testing.T) {
	guide, err := os.ReadFile("../../../docs/github-runners.md")
	if err != nil {
		t.Fatal(err)
	}
	find := func(marker string) string {
		t.Helper()
		for _, m := range regexp.MustCompile("(?s)```json\n(.*?)```").FindAllStringSubmatch(string(guide), -1) {
			if strings.Contains(m[1], marker) {
				return m[1]
			}
		}
		t.Fatalf("no JSON example with %s", marker)
		return ""
	}
	d := json.NewDecoder(strings.NewReader(find(`"cases"`)))
	d.DisallowUnknownFields()
	var req RunnerSiteRequest
	if err := d.Decode(&req); err != nil {
		t.Fatal(err)
	}
	site := runnerSiteProof{PoolLimit: req.PoolLimit, SiteLimit: req.SiteLimit, MaxCreating: req.MaxCreating, AllowedOrganizations: req.Organizations,
		Network: RunnerNetworkSettings{CIDR: req.CIDR, Gateway: req.Gateway, Resolver: req.Resolver, Deny: strings.Join(req.Deny, ",")}}
	problems := append(site.settingsProblems(), runnerGateProblems(req.Cases, time.Date(2027, 1, 6, 0, 0, 0, 0, time.UTC))...)
	if len(req.Cases) != 2 || len(problems) != len(requiredRunnerGateCases)-len(req.Cases) { // the example shows two of the cases
		t.Fatalf("%+v", problems)
	}
	for _, id := range requiredRunnerGateCases {
		if !strings.Contains(string(guide), "| "+id+" |") {
			t.Errorf("the guide does not say what %s asks", id)
		}
	}
	var answer struct{ Data RunnerSiteDraft }
	if err := json.Unmarshal([]byte(find(`"problems"`)), &answer); err != nil || len(answer.Data.Problems) != 2 || answer.Data.Problems[1] != problems[0] {
		t.Fatalf("%+v %v", answer, err)
	}
	digest := strings.Repeat("a", 64)
	if _, err := readRunnerApprovals([]byte(regexp.MustCompile(`<[^>]*>`).ReplaceAllString(find(`"commitments"`), digest))); err != nil {
		t.Fatal(err)
	}
}

// One operator file approves the image first and the site later. Everything that does not match it exactly stays closed.
func TestRunnerApprovalsFile(t *testing.T) {
	now := time.Now().UTC()
	doc, manifest := runnerEvidenceFixture(now)
	dir := t.TempDir()
	file := func(name string, v any) string {
		t.Helper()
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, b, 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	site := filepath.Join(dir, "site.json")
	load := func(v any) (RunnerApprovals, runnerEvidenceDoc, error) {
		t.Helper()
		a, err := LoadRunnerApprovals(file("approvals.json", v))
		if err != nil {
			t.Fatal(err)
		}
		got, err := loadRunnerSiteConfig(a, site, now)
		return a, got, err
	}

	// Restart 1: the image alone, no site file is configured.
	imageOnly := map[string]any{"schema": 1, "imageDigest": manifest}
	path := site
	site = ""
	a, got, err := load(imageOnly)
	if err != nil || !a.ImageApproved(manifest) || a.ImageApproved("sha256:"+strings.Repeat("9", 64)) || len(got.Sites) != 0 {
		t.Fatalf("image-only approval: %+v %v", got, err)
	}
	// Restart 2: the first site record is refused, and the startup error names the commitment to approve.
	site = path
	file("site.json", doc)
	var h Handler
	ready, err := h.ConfigureProductionRunnerSite(nil, a, site)
	if ready || !errors.Is(err, runners.ErrBlocked) {
		t.Fatalf("first site record: %t %v", ready, err)
	}
	reported := regexp.MustCompile(`sha256:[0-9a-f]{64}`).FindString(runners.Reason(err)) // what the API logs
	// Restart 3: with exactly the reported commitment.
	full := map[string]any{"schema": 1, "imageDigest": manifest, "commitments": []string{reported}}
	a, got, err = load(full)
	if err != nil || len(got.Sites) != 1 || !got.Sites[0].Nodes[0].valid(a.ImageApproved, now) {
		t.Fatalf("approved site refused: %v", err)
	}
	if got.Sites[0].Nodes[0].valid(a.ImageApproved, now.Add(2*time.Hour)) {
		t.Fatal("loaded proof survived its runtime expiry")
	}
	// The site is approved, its image is not.
	if _, _, err := load(map[string]any{"schema": 1, "commitments": full["commitments"]}); !errors.Is(err, runners.ErrBlocked) {
		t.Fatalf("site without an approved image: %v", err)
	}
	// Another record than the approved one: refused, and the log names the commitment to approve and nothing private.
	doc.Sites[0].AllowedOrganizations[0] = "other-org"
	file("site.json", doc)
	if _, _, err := load(full); !errors.Is(err, runners.ErrBlocked) || !strings.Contains(runners.Reason(err), "site record 1 is not approved, its commitment is "+runnerSiteCommitment(doc.Sites[0])) || strings.Contains(err.Error(), "other-org") || strings.Contains(err.Error(), doc.Sites[0].Nonce) {
		t.Fatalf("changed site record: %v", err)
	}

	for name, body := range map[string]string{
		"unknown field":     `{"schema":1,"imageDigest":"` + manifest + `","trust":true}`,
		"duplicate field":   `{"schema":1,"schema":1}`,
		"short digest":      `{"schema":1,"imageDigest":"sha256:44"}`,
		"tag":               `{"schema":1,"imageDigest":"latest"}`,
		"other schema":      `{"schema":2,"imageDigest":"` + manifest + `"}`,
		"listed twice":      `{"schema":1,"commitments":["` + manifest + `","` + manifest + `"]}`,
		"trailing document": `{"schema":1}{}`,
		"empty":             ``,
		"too large":         `{"schema":1}` + strings.Repeat(" ", maxRunnerFile),
	} {
		path := filepath.Join(dir, "bad.json")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if a, err := LoadRunnerApprovals(path); !errors.Is(err, runners.ErrBlocked) || a.ImageApproved(manifest) || len(a.sites) != 0 {
			t.Errorf("%s: %+v %v", name, a, err)
		}
	}
}

// A mounted Kubernetes Secret: ..data/<key> behind two symlinks, readable by everyone in the container.
func TestRunnerFilePermissions(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	real, link := filepath.Join(dir, "v1", "site.json"), filepath.Join(dir, "site.json")
	if err := errors.Join(os.WriteFile(real, []byte("{}"), 0o600), os.Symlink("v1", filepath.Join(dir, "..data")), os.Symlink("..data/site.json", link)); err != nil {
		t.Fatal(err)
	}
	for mode, ok := range map[os.FileMode]bool{0o600: true, 0o400: true, 0o440: true, 0o644: true, 0o664: false, 0o602: false} {
		if err := os.Chmod(real, mode); err != nil {
			t.Fatal(err)
		}
		if _, err := readRunnerFile(link); (err == nil) != ok {
			t.Errorf("mode %o: %v", mode, err)
		}
	}
	pipe := filepath.Join(dir, "pipe")
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{dir, pipe, "site.json", filepath.Join(dir, "missing")} {
		if _, err := readRunnerFile(path); !errors.Is(err, runners.ErrBlocked) || runners.Reason(err) == runners.ErrBlocked.Error() {
			t.Errorf("%s: %v", path, err)
		}
	}
}

// "trial" lets the product measure what only runner VMs can show: for 14 days, by the operator's own approval.
func TestRunnerTrial(t *testing.T) {
	now := time.Now().UTC()
	doc, manifest := runnerEvidenceFixture(now)
	pin := func(d string) bool { return d == manifest }
	admit := func(mine bool, days time.Duration) (runnerEvidenceDoc, error) {
		for i, g := range doc.Sites[0].Nodes[0].Gates {
			if g.ID == "S1(k)" || g.ID == "S4" {
				doc.Sites[0].Nodes[0].Gates[i].Result = "trial"
				doc.Sites[0].Nodes[0].Gates[i].ValidUntil = g.MeasuredAt.Add(days * 24 * time.Hour)
			}
		}
		raw, _ := json.Marshal(doc)
		return readRunnerEvidence(raw, map[string]bool{runnerSiteCommitment(doc.Sites[0]): mine}, pin, now)
	}
	got, err := admit(true, 14)
	if err != nil {
		t.Fatalf("trial refused: %v", err)
	}
	h := Handler{runnerGate: &qualifiedRunnerSite{proof: got}}
	if until := h.RunnerSites()["pve-test"]; !until.Equal(now.Add(-time.Hour).Add(14 * 24 * time.Hour)) {
		t.Fatalf("trial end: %v", until)
	}
	if got.Sites[0].Nodes[0].valid(pin, now.Add(14*24*time.Hour)) {
		t.Fatal("trial outlived its 14 days")
	}
	if _, err := admit(true, 15); !errors.Is(err, runners.ErrBlocked) {
		t.Fatalf("15 days: %v", err)
	}
	if _, err := admit(false, 14); !errors.Is(err, runners.ErrBlocked) {
		t.Fatalf("trial from a list that ships with the release: %v", err)
	}
	h.runnerGate.(*qualifiedRunnerSite).proof, _ = runnerEvidenceFixture(now)
	if until, ok := h.RunnerSites()["pve-test"]; !ok || !until.IsZero() {
		t.Fatalf("measured site shown as trial: %v", until)
	}
	if until := h.runnerGate.(*qualifiedRunnerSite).proof.Sites[0].openUntil(); !until.Equal(now.Add(time.Hour)) {
		t.Fatalf("a measured site takes jobs until %v", until)
	}
}

// Only a measured S1(l) case on every node admits the times of the job events
// as a billable interval.
func TestRunnerClockNeedsMeasuredS1l(t *testing.T) {
	now := time.Now().UTC()
	for _, tc := range []struct {
		name string
		edit func(second *runnerNodeProof, s1l int)
		want bool
	}{
		{"measured on both nodes", func(*runnerNodeProof, int) {}, true},
		{"trial on one node", func(n *runnerNodeProof, i int) { n.Gates[i].Result = "trial" }, false},
		{"missing on one node", func(n *runnerNodeProof, i int) { n.Gates = slices.Delete(n.Gates, i, i+1) }, false},
		{"another case on trial", func(n *runnerNodeProof, _ int) { n.Gates[0].Result = "trial" }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc, manifest := runnerEvidenceFixture(now)
			site := &doc.Sites[0]
			second := site.Nodes[0]
			second.Node, second.Template, second.Gates = "pve2", second.Template+1, slices.Clone(second.Gates)
			tc.edit(&second, slices.IndexFunc(second.Gates, func(g runnerGateProof) bool { return g.ID == "S1(l)" }))
			site.Nodes = append(site.Nodes, second)
			if tc.name != "missing on one node" && !site.valid(func(d string) bool { return d == manifest }, now) {
				t.Fatal("the fixture is not an admissible site")
			}
			g := &qualifiedRunnerSite{proof: doc}
			var want time.Time
			if tc.want {
				want = now.Add(time.Hour) // the first case that ends
			}
			if got := g.ClockProvenUntil("pve-test", "org-test"); !got.Equal(want) {
				t.Fatalf("proven until %v, want %v", got, want)
			}
			if !g.ClockProvenUntil("pve-test", "other-org").IsZero() {
				t.Fatal("an organization outside the record was billed")
			}
		})
	}
	if runnerClockProven(runnerSiteProof{}) {
		t.Fatal("a record without nodes was billed")
	}
}

// The earliest trial ends new work on every node, in a running replica as in one that loads the same record then.
func TestRunnerTrialCutoffIsTheSites(t *testing.T) {
	now := time.Now().UTC()
	doc, manifest := runnerEvidenceFixture(now)
	pin := func(d string) bool { return d == manifest }
	site := &doc.Sites[0]
	second := site.Nodes[0]
	second.Node, second.Template, second.Gates = "pve2", 9201, slices.Clone(second.Gates)
	site.Nodes = append(site.Nodes, second)
	for i, end := range []time.Duration{time.Minute, 7 * 24 * time.Hour} {
		g := site.Nodes[i].Gates
		for j := range g {
			g[j].ValidUntil = now.Add(30 * 24 * time.Hour)
		}
		g[len(g)-1].Result, g[len(g)-1].ValidUntil = "trial", now.Add(end)
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	approved := map[string]bool{runnerSiteCommitment(*site): true}
	cutoff := site.trialUntil()
	if !cutoff.Equal(now.Add(time.Minute)) || !site.openUntil().Equal(cutoff) {
		t.Fatalf("reported cutoff: %v, listener cutoff: %v", cutoff, site.openUntil())
	}
	for at, open := range map[time.Time]bool{now: true, cutoff.Add(-time.Second): true, cutoff: false, cutoff.Add(time.Hour): false} {
		_, err := readRunnerEvidence(raw, approved, pin, at)
		if slots := site.slots(8, pin, at); (err == nil) != open || (slots == 8) != open || (slots == 0) == open {
			t.Errorf("%s after the cutoff: reload %v, live slots %d", at.Sub(cutoff), err, slots)
		}
	}
	// A VM on the second node gets no network once the first node's trial is over: refused before any provider call, which
	// this empty handler could not make.
	site.Nodes[0].Gates[len(requiredRunnerGateCases)-1].ValidUntil = now.Add(-time.Second)
	g := qualifiedRunnerSite{h: &Handler{}, proof: doc, pin: pin}
	p := runners.Pool{ID: "pool", State: runners.Active, Config: runners.Config{ServiceID: site.Service, Organization: "org-test"}}
	v := runners.VM{PoolID: "pool", ProviderRevision: site.ProviderGeneration, Cluster: site.Cluster, Placement: runners.Placement{ServiceID: site.Service, Node: "pve2"}}
	if _, err := g.Settings(t.Context(), p, v); !errors.Is(err, runners.ErrBlocked) || !strings.Contains(runners.Reason(err), runnerSiteEnded) {
		t.Fatalf("network after the cutoff: %v", err)
	}
}

func TestRunnerSiteRefusesProviderNetworkOverlap(t *testing.T) {
	doc, _ := runnerEvidenceFixture(time.Now())
	settings := doc.Sites[0].Network
	n := externalservice.PVENetwork{CIDRPool: "10.100.0.0/16", BlockedCIDRs: []string{"8.8.4.8/32"}}
	if ranges, err := runnerProviderRanges(n, settings.CIDR); err != nil || !pve.RunnerDeniesRanges(settings.Deny, ranges) {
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
		if ranges, err := runnerProviderRanges(bad, settings.CIDR); err == nil && pve.RunnerDeniesRanges(settings.Deny, ranges) {
			t.Fatalf("accepted shared or unreadable network: %+v", bad)
		}
	}
}

// The operator can act on a changed Proxmox version only when the refusal names both sides.
func TestRunnerNodeVersionRefusalNamesBothVersions(t *testing.T) {
	doc, _ := runnerEvidenceFixture(time.Now())
	site := doc.Sites[0]
	for _, tc := range []struct{ name, row, want string }{
		{"record names the waiting update", `"OldVersion":"9.2.4","Version":"9.2.99"`, "Proxmox version differs from the review: installed 9.2.4, the site record names 9.2.99"},
		{"installed is the reviewed one", `"OldVersion":"9.2.99","Version":"9.3.1"`, "runner network, SDN objects or firewall differ"},
		{"not a version", `"Version":"secret text"`, "installed Proxmox version could not be read"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api2/json/nodes/pve1/certificates/info":
					fmt.Fprintf(w, `{"data":[{"filename":"pve-root-ca.pem","fingerprint":%q}]}`, site.Cluster)
				case "/api2/json/cluster/status":
					fmt.Fprint(w, `{"data":[{"type":"node","name":"pve1","online":1}]}`)
				case "/api2/json/nodes/pve1/apt/versions":
					fmt.Fprintf(w, `{"data":[{"Package":"pve-manager",%s}]}`, tc.row)
				default:
					http.Error(w, "no", http.StatusForbidden)
				}
			}))
			defer srv.Close()
			c, err := pve.New(pve.Config{APIURL: srv.URL, TokenID: "u@pve!t", Secret: "s"})
			if err != nil {
				t.Fatal(err)
			}
			err = (&qualifiedRunnerSite{}).checkNode(t.Context(), c, site, site.Nodes[0], 20)
			if !errors.Is(err, runners.ErrBlocked) || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "secret text") {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}
}
