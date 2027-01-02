//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/cloud/syncjob"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
)

func (rig *attachRig) peerCall(t *testing.T, method, path, body string) map[string]any {
	t.Helper()
	code, out := rig.do(t, method, "/admin/"+path, body)
	if code != http.StatusOK {
		t.Fatalf("%s %s: %d %v", method, path, code, out)
	}
	data, _ := out["data"].(map[string]any)
	return data
}

func (rig *attachRig) wantPeers(t *testing.T, id string, want ...string) {
	t.Helper()
	es, err := rig.esSvc.Get(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	if got := es.PVENetworkConfig().PeerCIDRs; !slices.Equal(got, want) {
		t.Errorf("%s: saved peer list %v, want %v", id, got, want)
	}
}

// Exercise the admin routes and run the services sync against the same providers.
func TestPeerFences(t *testing.T) {
	rig := newAttachRig(t)
	ctx := t.Context()
	var rules []string
	cluster := func(node, ip string) string {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch path := strings.TrimPrefix(r.URL.Path, "/api2/json"); {
			case path == "/version":
				fmt.Fprint(w, `{"data":{"version":"9.2.1"}}`)
			case path == "/cluster/status":
				fmt.Fprintf(w, `{"data":[{"type":"node","name":%q,"ip":%q}]}`, node, ip)
			case path == "/nodes/"+node+"/network":
				fmt.Fprintf(w, `{"data":[{"iface":"vmbr0","address":%q,"cidr":%q}]}`, ip, ip+"/24")
			case path == "/cluster/firewall/options":
				fmt.Fprint(w, `{"data":{"enable":1}}`)
			case path == "/cluster/firewall/rules" && r.Method == http.MethodPost:
				_ = r.ParseForm()
				rules = append(rules, r.PostForm.Encode())
				fmt.Fprint(w, `{"data":null}`)
			default:
				fmt.Fprint(w, `{"data":[]}`)
			}
		}))
		t.Cleanup(s.Close)
		return s.URL
	}
	operator := []string{"203.0.113.8/32", "10.12.0.0/16"}
	first := rig.mustAddPVE(t, pveBody("east", "east", cluster("east", "192.0.2.3"), pgdoc.M{"network": pgdoc.M{
		"cidrPool": "10.11.0.0/16", "blockedCidrs": operator, "peerBlockedCidrs": []string{"203.0.113.16/32"},
		"peering": pgdoc.M{"enabled": true},
	}}, nil))
	path := "service/" + first + "/peer-fence"
	read := func() map[string]any { return rig.peerCall(t, "GET", path, "") }
	job := syncjob.New(rig.projects, rig.esSvc, cloud.NewRepo(rig.db), nil).WithSDNLock(lock.New(rig.db)).
		WithPlatformInstallations(func(_ context.Context, id string) (bool, error) { return id == first, nil })
	render := func() []string {
		t.Helper()
		es, err := rig.esSvc.Get(ctx, first)
		if err != nil {
			t.Fatal(err)
		}
		n := es.PVENetworkConfig()
		if !slices.Equal(n.LocalBlockedCIDRs, operator) {
			t.Fatalf("operator entries changed: %v", n)
		}
		if n.Peering.Enabled {
			t.Fatal("a new provider's form switched network peering on")
		}
		rules = nil
		if _, err := job.Run(ctx); err != nil {
			t.Fatal(err)
		}
		return rules
	}
	before := render()
	rig.peerCall(t, "PUT", "service/"+first, `{"name":"east one"}`)
	rig.wantPeers(t, first)
	if after := render(); len(before) != 4 || !slices.Equal(before, after) || len(read()) != 0 {
		t.Fatalf("one location: %v, after save %v", before, after)
	}
	second := rig.mustAddPVE(t, pveBody("west", "west", cluster("west", "198.51.100.9"), pgdoc.M{"network": pgdoc.M{
		"cidrPool": "10.12.0.0/16", "blockedCidrs": []string{"203.0.113.97/32"},
	}}, nil))
	// Real stage 60 maintenance writes, not an upgrade that skipped the PUT.
	rig.peerCall(t, "PUT", "service/"+first, `{"config":{"csiGatewayTokenId":"gateway"},"secret":{"csiGatewaySecret":"fixture"}}`)
	if rig.stored(t, first)["config"].(map[string]any)["csiGatewayTokenId"] != "gateway" {
		t.Fatal("registration did not change")
	}
	rig.wantPeers(t, first)
	rig.wantPeers(t, second)
	if after := render(); !slices.Equal(before, after) {
		t.Fatalf("sync before confirmation: %v", after)
	}
	check := func(body string) string {
		return fmt.Sprint(rig.peerCall(t, "POST", "service/proxmox/auth?checks=all&externalServiceId="+second, body)["warnings"])
	}
	if msg := check(`{}`); !strings.Contains(msg, "10.11.0.0/16") || !strings.Contains(msg, "198.51.100.0/24") {
		t.Errorf("missing proposal: %s", msg)
	}
	plan := read()
	if got := fmt.Sprint(plan["proposed"]); got != "[198.51.100.0/24]" || fmt.Sprint(plan["unfenced"]) != got {
		t.Fatalf("proposal includes operator or redundant rules: %v", plan)
	}
	rig.wantPeers(t, first)
	for _, bad := range []string{`{}`, `{"confirmPeerBlockedCidrs":null}`, `{"confirmPeerBlockedCidrs":true}`} {
		if code, out := rig.do(t, "PUT", "/admin/"+path, bad); code != http.StatusBadRequest {
			t.Errorf("invalid confirmation: %d %v", code, out)
		}
	}
	confirm, _ := json.Marshal(pgdoc.M{"confirmPeerBlockedCidrs": plan["proposed"]})
	rig.peerCall(t, "PUT", path, string(confirm))
	rig.wantPeers(t, first, "198.51.100.0/24")
	rig.wantPeers(t, second)
	if after := render(); !strings.Contains(fmt.Sprint(after), "198.51.100.0%2F24") || read()["unfenced"] != nil {
		t.Errorf("no peer network in firewall: %v", after)
	}
	// The wildcard points at the public NIC, not the sandbox-side entry or proxy.
	rig.peerCall(t, "PUT", "service/"+second, `{"config":{"installerNetwork":{"sandboxIngress":"198.51.100.42"},
		"sandbox":{"pool":"workers","nodes":["203.0.113.128-203.0.113.143"],"proxy":{"address":"192.0.2.3"}}}}`)
	if msg := check(`{}`); !strings.Contains(msg, "198.51.100.42") || !strings.Contains(msg, "198.51.100.0/24") || !strings.Contains(msg, "203.0.113.128/28") {
		t.Errorf("missing public overlap or workers: %s", msg)
	}
	code, out := rig.do(t, "PUT", "/admin/"+path, string(confirm))
	errs, _ := out["errors"].(map[string]any)
	details, _ := errs["details"].(map[string]any)
	fresh, _ := details["peerFence"].(map[string]any)
	if code != http.StatusConflict || !slices.Equal(anyStrings(fresh["proposed"]), []string{"198.51.100.9/32", "203.0.113.128/28"}) {
		t.Fatalf("stale confirmation: %d %v", code, out)
	}
	if plan := read(); fmt.Sprint(plan["current"]) != "[198.51.100.0/24]" || fmt.Sprint(plan["unfenced"]) != "[203.0.113.128/28]" || !strings.Contains(fmt.Sprint(plan["warnings"]), "198.51.100.42") {
		t.Errorf("no drift: %v", plan)
	}
	// Stage 60 replaces local blocks from inventory. Its PUT need not echo the peer list.
	rig.peerCall(t, "PUT", "service/"+first, `{"config":{"network":{"cidrPool":"10.11.0.0/16","blockedCidrs":["10.12.0.0/16"],"sandboxCidrs":[" 203.0.113.131/28 "]}}}`)
	rig.wantPeers(t, first, "198.51.100.0/24")
	if es, err := rig.esSvc.Get(ctx, first); err != nil || !slices.Equal(es.PVENetworkConfig().LocalBlockedCIDRs, []string{"10.12.0.0/16"}) {
		t.Fatalf("installer did not remove the local block: %v", err)
	}
	if got := read(); fmt.Sprint(got["proposed"]) != "[198.51.100.9/32]" || !strings.Contains(fmt.Sprint(got["warnings"]), "the local sandbox network") {
		t.Errorf("proposal overlaps the local sandbox: %v", got)
	}
	rig.peerCall(t, "PUT", "service/"+first, `{"config":{"network":{"cidrPool":"10.11.0.0/16","blockedCidrs":["203.0.113.8/32","10.12.0.0/16"],"peerBlockedCidrs":["0.0.0.0/0"]}}}`)
	rig.wantPeers(t, first, "198.51.100.0/24")
	// Confirm the replacement, then let a new installer PUT change the proposal again.
	confirm, _ = json.Marshal(pgdoc.M{"confirmPeerBlockedCidrs": fresh["proposed"]})
	rig.peerCall(t, "PUT", path, string(confirm))
	rig.peerCall(t, "PUT", "service/"+second, `{"config":{"installerNetwork":null,"sandbox":null}}`)
	rig.wantPeers(t, first, "198.51.100.9/32", "203.0.113.128/28")
	mustInsert(t, rig.db, "externalService", pgdoc.M{"_id": "store", "type": "CLOUD", "status": "PUBLIC", "name": "Buckets",
		"config": pgdoc.M{"provider": "rustfs", "s3Endpoint": "https://198.51.100.42", "adminApiUrl": "https://198.51.100.9:9443"}})
	if plan := read(); fmt.Sprint(plan["proposed"]) != "[198.51.100.9/32]" || !strings.Contains(fmt.Sprint(plan["warnings"]), "198.51.100.42") {
		t.Errorf("S3 ingress: %v", plan)
	}
	if _, err := rig.db.C("externalService").SetByID(ctx, "store", pgdoc.M{"config.s3WebsiteEndpoint": "https://"}, nil); err != nil {
		t.Fatal(err)
	}
	if got := read(); got["proposed"] != nil || !strings.Contains(fmt.Sprint(got["warnings"]), "Check DNS") {
		t.Errorf("unresolved public address: %v", got)
	}
	if _, err := rig.db.C("externalService").DeleteByID(ctx, "store"); err != nil {
		t.Fatal(err)
	}
	moved := cluster("west", "203.0.113.9")
	// The stored token does not go to another address (TestProxmoxTokenStaysWithItsAddresses): the preview enters it again.
	if msg := check(fmt.Sprintf(`{"apiUrl":%q,"tokenId":"t@pve!t","tokenSecret":"s"}`, moved)); !strings.Contains(msg, "203.0.113.0/24") {
		t.Errorf("did not preview the edited connection: %s", msg)
	}
	rig.peerCall(t, "DELETE", "service/"+second, "")
	rig.wantPeers(t, first, "198.51.100.9/32", "203.0.113.128/28")
	rig.peerCall(t, "PUT", path, `{"confirmPeerBlockedCidrs":[]}`)
	rig.wantPeers(t, first)
	if after := render(); !slices.Equal(before, after) || len(read()) != 0 {
		t.Errorf("after explicit removal: %v, want %v", after, before)
	}
}

func TestPeerFenceInstallation(t *testing.T) {
	rig := newAttachRig(t)
	ctx := t.Context()
	store := platformlife.NewStore(rig.db, rig.enc)
	if err := store.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	rig.adminH.SetPlatform(store)
	add := func(region, ip, pool string) string {
		return rig.mustAddPVE(t, pveBody(region, region, newMemberPVE(t, 0, region+"="+ip).url,
			pgdoc.M{"network": pgdoc.M{"cidrPool": pool}, "importStorage": "templates"}, nil))
	}
	first := add("east", "10.200.200.206", "10.11.0.0/16")
	second := add("west", "198.51.100.3", "10.12.0.0/16")
	body := func(rev int64) string {
		return strings.NewReplacer(
			"svc-pve", second,
			`"name":"dbaas"`, `"name":"dbaas","autoscale":{"enabled":true,"min":1,"max":2}`,
			`"seed":`, `"sandbox":{"placement":"shared","nodeRange":"10.200.200.64/28","proxyAddress":"10.200.200.210",
			"count":1,"nodes":["pve1"],"cores":2,"memoryMiB":4096,"diskGiB":40,"domain":"sbx.example.org"},"seed":`,
		).Replace(platformBody("10.200.200.1", 2, rev))
	}
	base := "platform/installations"
	created := rig.peerCall(t, "POST", base, body(0))
	id := created["id"].(string)
	rig.wantPeers(t, first)
	rig.wantPeers(t, second)
	path := "service/" + first + "/peer-fence"
	read := func() map[string]any { return rig.peerCall(t, "GET", path, "") }
	mustInsert(t, rig.db, "externalService", pgdoc.M{"_id": "kube", "name": "Kubernetes", "type": "CLOUD", "config": pgdoc.M{
		"provider": "kamaji", "cluster": pgdoc.M{"proxmoxServiceId": first}}})
	if got := rig.peerCall(t, "GET", "service/"+second+"/peer-fence", ""); !strings.Contains(fmt.Sprint(got["warnings"]), "stage 60") {
		t.Errorf("no registration warning: %v", got)
	}
	if _, err := rig.db.C("externalService").SetByID(ctx, "kube", pgdoc.M{"config.platformInstallationId": "pi-old", "config.platformReplaced": true}, nil); err != nil {
		t.Fatal(err)
	}
	if got := rig.peerCall(t, "GET", "service/"+second+"/peer-fence", ""); !strings.Contains(fmt.Sprint(got["warnings"]), "stage 60") {
		t.Errorf("no registration warning for a kept provider: %v", got)
	}
	rig.peerCall(t, "PUT", "service/"+first, `{"config":{"installerNetwork":{"platformCidrs":["192.0.2.32/28"],"loadBalancers":["198.51.100.1-198.51.100.8"]}}}`)
	if got := read(); strings.Contains(fmt.Sprint(got["proposed"]), "198.51.100.3/32") || !strings.Contains(fmt.Sprint(got["warnings"]), "load balancer range") {
		t.Errorf("installer load balancer: %v", got)
	}
	if got := rig.peerCall(t, "GET", "service/"+second+"/peer-fence", ""); !strings.Contains(fmt.Sprint(got["warnings"]), "load balancer range") || !strings.Contains(fmt.Sprint(got["proposed"]), "192.0.2.32/28") {
		t.Errorf("missing load balancer overlap: %v", got)
	}
	// A named machine API distinct from the provider's configured URL and node networks. No outside DNS.
	setAPI := func(url string) {
		if _, err := rig.db.C(platformlife.InstallationCollection).SetByID(ctx, id, pgdoc.M{"spec.pveApiUrl": url}, nil); err != nil {
			t.Fatal(err)
		}
	}
	setAPI("https://localhost:8006")
	if got := fmt.Sprint(read()["proposed"]); !strings.Contains(got, "127.0.0.1/32") {
		t.Errorf("missing named API: %s", got)
	}
	setAPI("https://[::1]:8006")
	if got := fmt.Sprint(rig.peerCall(t, "POST", "service/proxmox/auth?checks=all&externalServiceId="+first, `{}`)["warnings"]); !strings.Contains(got, "installation API") {
		t.Errorf("missing DNS warning: %s", got)
	}
	setAPI("https://10.200.200.2:8006")
	plan := read()
	saved := anyStrings(plan["proposed"])
	for _, cidr := range []string{"10.200.200.2/32", "10.200.200.10/32", "10.200.200.20/32", "10.200.200.32/28", "10.200.200.64/28"} {
		if !slices.Contains(saved, cidr) {
			t.Errorf("missing %s in %v", cidr, plan)
		}
	}
	confirm, _ := json.Marshal(pgdoc.M{"confirmPeerBlockedCidrs": saved})
	rig.peerCall(t, "PUT", path, string(confirm))

	// Resume Apply at its final provider write. Remove sees an empty cluster with its seed gone.
	// Both stages call PlatformSandboxSite: the reservation must appear and then disappear.
	worker := platformlife.Runner{Jobs: rig.jobs, State: store, Provider: rig.esSvc.Get,
		SandboxSite: rig.adminH.PlatformSandboxSite, Disable: rig.adminH.PlatformDisable}
	run := func(kind, answer string, peers ...string) {
		t.Helper()
		job, err := store.StartRun(ctx, rig.jobs, id, kind, "op", answer, "", "", platformlife.SeedBackup{}, platformlife.RollRead{}, false, false, nil)
		if err != nil {
			t.Fatal(err)
		}
		if kind == platformlife.RunApply {
			if err := store.Mutate(ctx, job.ID, func(r *platformlife.Run, in *platformlife.Installation, sec *platformlife.Secrets) error {
				for i := range r.Stages[:len(r.Stages)-1] {
					r.Stages[i].State = platformlife.StageDone
				}
				in.Status.Clusters = []platformlife.ClusterStatus{{Name: platformlife.ClusterName}}
				sec.CAPI = &platformlife.TokenCredential{TokenID: pve.CAPITokenID, Secret: plantedCAPI}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		// Also exercise the network write made when the sandbox machines arrive or leave.
		in, err := store.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		site := &platformlife.SandboxSite{Range: in.Spec.Sandbox.NodeRange}
		if kind == platformlife.RunApply {
			site.Config = platformlife.SandboxSiteConfig(platformlife.RenderInput{ID: id,
				Cluster: platformlife.RenderCluster{Endpoint: in.Spec.Clusters[0].Endpoint},
				Sandbox: &platformlife.RenderSandbox{Mode: platformlife.SandboxShared, NodeRange: site.Range, PlatformPrefix: in.Spec.Network.Prefix}})
		}
		if err := worker.SandboxSite(ctx, in, site); err != nil {
			t.Fatal(err)
		}
		if es, err := rig.esSvc.Get(ctx, second); err != nil || slices.Contains(es.PVENetworkConfig().SandboxCIDRs, site.Range) != (kind == platformlife.RunApply) {
			t.Fatalf("%s did not update the sandbox network: %v", kind, err)
		}
		rig.wantPeers(t, second, peers...)
		if did, err := worker.RunOnce(ctx); err != nil || !did {
			t.Fatalf("%s not claimed: %v", kind, err)
		}
		if result, err := store.Run(ctx, job.ID); err != nil || result == nil || result.State != platformlife.RunSucceeded {
			t.Fatalf("%s: %+v, %v", kind, result, err)
		}
		if es, err := rig.esSvc.Get(ctx, second); err != nil || (len(es.PVEConfig().ReservedPlatformMemory) > 0) != (kind == platformlife.RunApply) {
			t.Fatalf("%s did not update the provider reservation: %v", kind, err)
		}
		rig.wantPeers(t, first, saved...)
		rig.wantPeers(t, second, peers...)
	}
	remove := "remove " + created["name"].(string)
	run(platformlife.RunApply, "")
	// Save a new node range over the old MetalLB range without applying it. Live VIPs must stay reachable.
	updated := strings.NewReplacer(
		"10.200.200.200-10.200.200.220", "10.200.200.220-10.200.200.230", `"proxyAddress":"10.200.200.210"`, `"proxyAddress":"10.200.200.220"`,
		"10.200.200.30-10.200.200.49", "10.200.200.200-10.200.200.211",
	).Replace(body(1))
	rig.peerCall(t, "PUT", base+"/"+id, updated)
	rig.wantPeers(t, first, saved...)
	if got := fmt.Sprint(read()["proposed"]); !strings.Contains(got, "10.200.200.200/29") {
		t.Errorf("missing new proposal: %s", got)
	}
	run(platformlife.RunRemove, remove)
	other := "service/" + second + "/peer-fence"
	peers := anyStrings(rig.peerCall(t, "GET", other, "")["proposed"])
	if len(peers) == 0 {
		t.Fatal("no proposal on the installation's provider")
	}
	confirm, _ = json.Marshal(pgdoc.M{"confirmPeerBlockedCidrs": peers})
	rig.peerCall(t, "PUT", other, string(confirm))
	run(platformlife.RunApply, "", peers...)
	run(platformlife.RunRemove, remove, peers...)
}
