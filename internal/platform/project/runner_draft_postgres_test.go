package project

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/cloud/runners"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
	"github.com/mutex-solutions/proxcloud/internal/templateupdates"
)

// draftSite is a prepared runner site: a provider with a sealed token, a Proxmox with the runner pool and network, and
// an approved image that was imported, tested and published on its only node.
type draftSite struct {
	*testing.T
	s         *runnerSite
	pve       map[string]string // path -> data of the answer
	images    *templateupdates.Service
	approvals RunnerApprovals
	provider  externalservice.ExternalService
	request   RunnerSiteRequest
	secret    string
}

func newDraftSite(t *testing.T) *draftSite {
	s := newRunnerSite(t)
	now := time.Now().UTC().Truncate(time.Second)
	d := &draftSite{T: t, s: s, secret: "do-not-show-this-token"}
	manifest := "sha256:" + strings.Repeat("a", 64)
	p := templateupdates.VMPayload{Version: 1, Package: "proxcloud-vm-ubuntu-2404-runner", OS: pve.RunnerImageSlug, Variant: "os", BuildVersion: "20261230120000", Tag: "ubuntu-2404-runner-os-20261230120000-0123456789ab",
		Digest: manifest, DiskDigest: "sha256:" + strings.Repeat("b", 64), DiskBytes: 1 << 30, VirtualSizeBytes: 10 << 30, ServiceID: "compute", Node: "pve1", ImportStorage: "staging", DiskStorage: "fast"}
	tags := strings.Join([]string{pve.TagManaged, pve.TagRunnerImage, pve.TagTemplateImage + p.OS, pve.TagTemplateVersion + p.BuildVersion[:12], templateupdates.TagSource + strings.Repeat("a", 12), templateupdates.TagImport}, ";")
	d.pve = map[string]string{
		"access/acl":             `[]`,
		"cluster/sdn/zones":      `[{"zone":"pcrunzon","type":"simple","nodes":"pve1"}]`,
		"cluster/sdn/vnets":      `[{"vnet":"pcrunnet","zone":"pcrunzon"}]`,
		"cluster/status":         `[{"name":"pve1","type":"node","ip":"203.0.113.8","online":1}]`,
		"cluster/firewall/ipset": `[]`, "cluster/firewall/groups": `[]`, "cluster/firewall/rules": `[]`,
		"cluster/firewall/options":            `{"enable":1}`,
		"cluster/sdn/vnets/pcrunnet/subnets":  `[{"subnet":"pcrunzon-10.35.2.0-24","cidr":"10.35.2.0/24","gateway":"10.35.2.1","snat":1}]`,
		"nodes":                               `[{"node":"pve1","status":"online"}]`,
		"nodes/pve1/network":                  `[{"iface":"vmbr0","address":"203.0.113.8"}]`,
		"nodes/pve1/firewall/options":         `{"nftables":1}`,
		"nodes/pve1/certificates/info":        fmt.Sprintf(`[{"filename":"pve-root-ca.pem","fingerprint":%q}]`, strings.Repeat("c", 64)),
		"nodes/pve1/apt/versions":             `[{"Package":"pve-manager","Version":"9.2.4"}]`,
		"nodes/pve1/qemu/9200/config":         fmt.Sprintf(`{"template":1,"digest":%q,"name":%q,"scsihw":"virtio-scsi-single","scsi0":"fast:base-9200-disk-0,size=10G","boot":"order=scsi0","tags":%q}`, strings.Repeat("d", 40), templateupdates.TemplateName(p), tags),
		"pools/proxcloud-runners":             `{"comment":"proxcloud: managed runner VMs"}`,
		"storage":                             `[{"storage":"fast","type":"lvmthin","content":"images"}]`,
		"nodes/pve1/qemu/9200/firewall/rules": `[]`,
		"resources/node":                      `[{"type":"node","node":"pve1","status":"online","maxcpu":8,"maxmem":68719476736}]`,
		"resources/vm":                        fmt.Sprintf(`[{"type":"qemu","node":"pve1","vmid":9200,"template":1,"pool":"pc-templates","maxdisk":10737418240,"tags":%q}]`, tags),
		"resources/storage":                   `[{"type":"storage","storage":"fast","node":"pve1","status":"available","maxdisk":1099511627776,"disk":0,"content":"images"}]`,
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/api2/json/")
		switch path {
		case "access/permissions":
			p := r.URL.Query().Get("path")
			fmt.Fprintf(w, `{"data":{%q:{"Sys.Audit":1,"SDN.Audit":1}}}`, p)
			return
		case "cluster/resources":
			path = "resources/" + r.URL.Query().Get("type")
		}
		data, ok := d.pve[path]
		if !ok || r.Method != http.MethodGet { // a draft writes nothing
			t.Errorf("unexpected %s %s", r.Method, path)
			w.WriteHeader(http.StatusTeapot)
			return
		}
		fmt.Fprintf(w, `{"data":%s}`, data)
	}))
	t.Cleanup(srv.Close)
	github := http.DefaultTransport // the harness answers for GitHub on it; Proxmox is a real server here
	http.DefaultTransport = roundTrip(func(r *http.Request) (*http.Response, error) {
		if strings.HasPrefix(srv.URL, "http://"+r.URL.Host) {
			return srv.Client().Transport.RoundTrip(r)
		}
		return github.RoundTrip(r)
	})

	d.provider = externalservice.ExternalService{Type: externalservice.TypeCloud, Status: externalservice.StatusPublic, Config: map[string]any{"provider": "proxmox", "apiUrl": srv.URL, "tokenId": "proxcloud@pve!platform",
		"network": map[string]any{"cidrPool": "10.100.0.0/16"}}, Secret: map[string]any{"tokenSecret": s.enc.Encrypt(d.secret)}}
	d.saveProvider()
	s.h.esSvc = externalservice.NewService(externalservice.NewRepo(s.db), s.enc)
	s.h.sdnLock = lock.New(s.db)
	s.h.SetProxmox(func(es *externalservice.ExternalService) (*pve.Service, error) {
		c, err := pve.New(es.PVEConfig())
		return &pve.Service{C: c}, err
	})

	d.approvals = RunnerApprovals{ImageDigest: manifest}
	d.images = &templateupdates.Service{DB: s.db, Receipts: templateupdates.PGReceipts{DB: s.db}, Smokes: templateupdates.PGSmokes{DB: s.db}, VMEnabled: true, RunnerImageDigest: d.approvals.ImageDigest}
	s.must(errors.Join(d.images.Receipts.Ensure(t.Context()), d.images.Smokes.Ensure(t.Context())))
	s.must(d.images.Receipts.Save(t.Context(), &templateupdates.Receipt{ID: "import", Kind: "vm", Payload: p, Step: templateupdates.StepSucceeded, VMID: 9200, CreatedAt: now.Add(-2 * time.Hour)}))
	s.must(d.images.Smokes.SaveSmoke(t.Context(), &templateupdates.SmokeReceipt{ID: "smoke", ImportID: "import", Result: templateupdates.SmokePass, Step: templateupdates.SmokeFinished, Cleaned: true, TemplateConfigDigest: strings.Repeat("e", 40),
		Payload:   templateupdates.SmokePayload{ImportID: "import", ServiceID: "compute", Node: "pve1", DiskStorage: "fast", Digest: manifest, OS: p.OS, TemplateVMID: 9200},
		CreatedAt: now.Add(-time.Hour), FinishedAt: &now, CleanedAt: &now, Checks: templateupdates.SmokeChecks{RunnerLinked: true}}))

	d.request = RunnerSiteRequest{ServiceID: "compute", Nodes: []string{"pve1"}, CIDR: "10.35.2.0/24", Gateway: "10.35.2.1", Resolver: "9.9.9.9", Deny: []string{"8.8.4.0/24"},
		PoolLimit: 4, SiteLimit: 8, MaxCreating: 2, Organizations: []string{"acme"}}
	for _, id := range append(slices.Clone(requiredRunnerGateCases), "S4(project-static)") {
		d.request.Cases = append(d.request.Cases, runnerGateProof{ID: id, Result: "trial", ReviewRef: "tests/site-1", MeasuredAt: now.Add(-time.Hour), ValidUntil: now.Add(24 * time.Hour)})
	}
	return d
}

func (d *draftSite) saveProvider() {
	d.Helper()
	d.s.must(d.s.db.C("externalService").Upsert(d.Context(), "compute", d.provider))
}

func (d *draftSite) draft() RunnerSiteDraft {
	d.Helper()
	es, err := d.s.h.esSvc.Get(d.Context(), "compute")
	d.s.must(err)
	return d.s.h.DraftRunnerSite(d.Context(), d.images, d.approvals, es, d.request)
}

// The answer, saved as it is, and its commitment go through the files of an operator and the code of a start.
func (d *draftSite) start(site any, commitments ...string) (bool, error) {
	d.Helper()
	dir := d.TempDir()
	save := func(name string, v any) string {
		b, err := json.Marshal(v)
		d.s.must(err)
		path := filepath.Join(dir, name)
		d.s.must(os.WriteFile(path, b, 0o600))
		return path
	}
	a, err := LoadRunnerApprovals(save("approvals.json", map[string]any{"schema": 1, "imageDigest": d.approvals.ImageDigest, "commitments": commitments}))
	d.s.must(err)
	return d.s.h.ConfigureProductionRunnerSite(d.images, a, save("site.json", site))
}

func TestRunnerSiteDraftIsAdmittedOnceApproved(t *testing.T) {
	d := newDraftSite(t)
	draft := d.draft()
	if len(draft.Problems) != 0 || draft.SiteFile == nil {
		t.Fatalf("a prepared site has problems: %+v", draft.Problems)
	}
	body, err := json.Marshal(draft)
	d.s.must(err)
	stored, _ := json.Marshal(d.provider.Secret)
	var sealed map[string]string
	d.s.must(json.Unmarshal(stored, &sealed))
	if strings.Contains(string(body), d.secret) || strings.Contains(string(body), sealed["tokenSecret"]) || strings.Contains(string(body), "platform") {
		t.Fatal("the draft shows the provider's credentials")
	}
	if n := draft.SiteFile.Sites[0].Nodes[0]; len(n.Gates) != len(requiredRunnerGateCases) || len(n.NetworkGates) != 1 {
		t.Fatalf("%d cases, %d of project networks", len(n.Gates), len(n.NetworkGates))
	}
	if _, ok := d.s.h.runnerGate.(noRunnerSite); !ok || d.s.h.RunnerRuntimeConfigured() {
		t.Fatal("a draft admitted the site")
	}
	if again := d.draft(); again.Commitment == draft.Commitment || again.SiteFile.Sites[0].Nonce == draft.SiteFile.Sites[0].Nonce {
		t.Fatal("two drafts share a nonce")
	}

	var answer struct {
		SiteFile   json.RawMessage
		Commitment string
	}
	d.s.must(json.Unmarshal(body, &answer))
	if ready, err := d.start(answer.SiteFile); ready || !errors.Is(err, runners.ErrBlocked) || !strings.Contains(err.Error(), answer.Commitment) {
		t.Fatalf("started without an approval: %t %v", ready, err)
	}
	for name, edit := range map[string]func(*runnerSiteProof){
		"case omitted": func(s *runnerSiteProof) { s.Nodes[0].Gates = s.Nodes[0].Gates[1:] },
		"date moved": func(s *runnerSiteProof) {
			s.Nodes[0].Gates[0].ValidUntil = s.Nodes[0].Gates[0].ValidUntil.Add(time.Hour)
		},
		"other provider":   func(s *runnerSiteProof) { s.ProviderGeneration = strings.Repeat("1", 64) },
		"other network":    func(s *runnerSiteProof) { s.NetworkDigest = strings.Repeat("1", 64) },
		"other template":   func(s *runnerSiteProof) { s.Nodes[0].Template++ },
		"another customer": func(s *runnerSiteProof) { s.AllowedOrganizations = []string{"other"} },
	} {
		var doc runnerEvidenceDoc
		d.s.must(json.Unmarshal(answer.SiteFile, &doc))
		edit(&doc.Sites[0])
		if ready, err := d.start(doc, answer.Commitment); ready || !errors.Is(err, runners.ErrBlocked) {
			t.Errorf("%s: %t %v", name, ready, err)
		}
	}
	if ready, err := d.start(answer.SiteFile, answer.Commitment); !ready || err != nil {
		t.Fatalf("the approved draft is refused: %v", err)
	}

	// Admission reads the live site: what the record binds must still be there.
	g := d.s.h.runnerGate.(*qualifiedRunnerSite)
	admitted := func() error {
		site := g.proof.Sites[0]
		_, ps, err := g.provider(t.Context(), site)
		if err != nil {
			return err
		}
		return g.checkNode(t.Context(), ps.C, site, site.Nodes[0], 40)
	}
	d.s.must(admitted())
	for path, change := range map[string][2]string{
		"cluster/sdn/zones":           {`"nodes"`, `"mtu":1400,"nodes"`},
		"nodes/pve1/qemu/9200/config": {strings.Repeat("d", 40), strings.Repeat("f", 40)},
		"nodes/pve1/apt/versions":     {"9.2.4", "9.2.5"},
	} {
		before := d.pve[path]
		d.pve[path] = strings.Replace(before, change[0], change[1], 1)
		if admitted() == nil {
			t.Errorf("admitted after a change of %s", path)
		}
		d.pve[path] = before
	}
	d.provider.Secret = map[string]any{"tokenSecret": d.s.enc.Encrypt("rotated")}
	d.saveProvider()
	if admitted() == nil {
		t.Error("admitted after the provider's token changed")
	}
}

// Every refusal names its check and what to do, all of them at once, and no record leaves with a problem.
func TestRunnerSiteDraftNamesWhatIsMissing(t *testing.T) {
	d := newDraftSite(t)
	config, request, answers, images, approvals := d.provider.Config, d.request, d.pve, d.images, d.approvals
	with := func(path, data string) func() { return func() { d.pve[path] = data } }
	setting := func(key string, v any) func() {
		return func() {
			d.provider.Config = maps.Clone(config)
			d.provider.Config[key] = v
			d.saveProvider()
		}
	}
	for name, tc := range map[string]struct {
		spoil func()
		check string
		want  string
	}{
		"case missing":     {func() { d.request.Cases = d.request.Cases[1:] }, "case", "S0: it is missing"},
		"case expired":     {func() { d.request.Cases[3].ValidUntil = time.Now().Add(-time.Minute) }, "case", "S1(c): it has expired"},
		"trial too long":   {func() { d.request.Cases[3].ValidUntil = time.Now().Add(15 * 24 * time.Hour) }, "case", "at most 14 days"},
		"limits":           {func() { d.request.SiteLimit = 500 }, "limits", "addresses for only 253 runners"},
		"organization":     {func() { d.request.Organizations = []string{"not_a_login"} }, "organizations", "not_a_login"},
		"resolver":         {func() { d.request.Resolver = "10.0.0.53" }, "network", "resolver"},
		"unknown node":     {func() { d.request.Nodes = []string{"pve9"} }, "nodes", "not in this cluster"},
		"TLS off":          {setting("insecureTls", true), "tls", "turn verification on"},
		"provider network": {setting("network", map[string]any{"cidrPool": "10.100.0.0/16", "blockedCidrs": []any{"8.8.8.0/24"}}), "deny", "8.8.8.0/24"},
		"no pool":          {with("pools/proxcloud-runners", `{"comment":"mine"}`), "pool", "prepare the runner site"},
		"no zone":          {func() { d.pve["cluster/sdn/zones"], d.pve["cluster/sdn/vnets"] = `[]`, `[]` }, "network", "prepare the runner site"},
		"foreign edit":     {with("cluster/sdn/vnets", `[{"vnet":"pcrunnet","zone":"pcrunzon"},{"vnet":"tenant1","zone":"z","state":"new"}]`), "network", "vnet tenant1 has a change that is not applied"},
		"node address":     {with("nodes/pve1/network", `[{"iface":"vmbr0","address":"8.8.8.8"}]`), "network", "8.8.8.8/32"},
		"firewall off":     {with("cluster/firewall/options", `{"enable":0}`), "network", "datacenter firewall is switched off"},
		"iptables":         {with("nodes/pve1/firewall/options", `{"nftables":0}`), "network", "nftables"},
		"not published":    {with("resources/vm", `[]`), "image", "import the approved one there"},
		"shared store":     {with("storage", `[{"storage":"fast","type":"nfs","content":"images"}]`), "store", "local LVM-thin or ZFS"},
		"template edited": {func() {
			d.pve["nodes/pve1/qemu/9200/config"] = strings.Replace(d.pve["nodes/pve1/qemu/9200/config"], `"template"`, `"net0":"virtio,bridge=vmbr0","template"`, 1)
		}, "image", "was changed after its import"},
		"not tested":   {func() { d.approvals.ImageDigest = "sha256:" + strings.Repeat("9", 64) }, "image", "passed smoke test"},
		"not approved": {func() { d.approvals = RunnerApprovals{} }, "image", "PROXCLOUD_GITHUB_RUNNER_APPROVALS_FILE"},
		"updates off":  {func() { d.images = &templateupdates.Service{} }, "image", "PROXCLOUD_TEMPLATE_UPDATES_VM_ENABLED"},
	} {
		t.Run(name, func(t *testing.T) {
			d.request, d.pve, d.images, d.approvals = request, map[string]string{}, images, approvals
			d.request.Cases = slices.Clone(request.Cases)
			for k, v := range answers {
				d.pve[k] = v
			}
			d.provider.Config = config
			d.saveProvider()
			tc.spoil()
			got := d.draft()
			if got.SiteFile != nil || got.Commitment != "" {
				t.Error("a record came with the problems")
			}
			if !slices.ContainsFunc(got.Problems, func(p RunnerSiteProblem) bool { return p.Check == tc.check && strings.Contains(p.Message, tc.want) }) {
				t.Errorf("want %s with %q, got %+v", tc.check, tc.want, got.Problems)
			}
		})
	}
}
