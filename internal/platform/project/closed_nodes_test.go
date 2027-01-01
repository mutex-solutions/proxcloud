package project

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/cloud/runners"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/pveflavor"
)

// The second node has sixteen times the free memory. Check that it wins with the
// gate open, then close it without changing the provider or the Proxmox replies.
func twoNodeSite(t *testing.T) *draftSite {
	t.Helper()
	d := newDraftSite(t)
	d.pve["nodes"] = `[{"node":"pve1","status":"online","maxcpu":8,"maxmem":17179869184},
		{"node":"pve2","status":"online","maxcpu":64,"maxmem":274877906944}]`
	d.pve["cluster/replication"] = `[]`
	for _, key := range []string{"resources/node", "resources/storage", "resources/vm"} {
		row := strings.Trim(d.pve[key], "[]")
		second := strings.NewReplacer("pve1", "pve2", "9200", "9201").Replace(row)
		d.pve[key] = "[" + row + "," + second + "]"
	}
	h := d.s.h
	h.SetPVEFlavors(pveflavor.New(d.s.db))
	d.s.must(h.pveFlavors.Save(t.Context(), &pveflavor.Flavor{Slug: "small", VCPUs: 2, RAMMb: 2048, DiskGb: 40, Active: true}))
	h.SetProxmox(func(es *externalservice.ExternalService) (*pve.Service, error) {
		return pve.NewService(es.PVEConfig(), es.ID, es.PVEPoolPrefix())
	})
	return d
}

func TestClosedNodeRunnerAdmission(t *testing.T) {
	ctx := t.Context()
	d := twoNodeSite(t)
	d.request.Nodes = []string{"pve1", "pve2"}
	d.pve["cluster/sdn/zones"] = `[{"zone":"pcrunzon","type":"simple","nodes":"pve1,pve2"}]`
	d.pve["cluster/status"] = `[{"type":"cluster","name":"compute","nodes":2,"quorate":1},
		{"name":"pve1","type":"node","ip":"203.0.113.8","online":1},{"name":"pve2","type":"node","ip":"203.0.113.9","online":1}]`
	second := strings.NewReplacer("pve1", "pve2", "9200", "9201", "203.0.113.8", "203.0.113.9")
	for path, reply := range d.pve {
		if strings.HasPrefix(path, "nodes/pve1/") {
			d.pve[second.Replace(path)] = second.Replace(reply)
		}
	}
	image, err := d.images.Receipts.Load(ctx, "import")
	d.s.must(err)
	image.ID, image.Payload.Node, image.VMID = "import2", "pve2", 9201
	d.s.must(d.images.Receipts.Save(ctx, image))
	smoke, err := d.images.Smokes.LoadSmoke(ctx, "smoke")
	d.s.must(err)
	smoke.ID, smoke.ImportID, smoke.Payload.ImportID = "smoke2", image.ID, image.ID
	smoke.Payload.Node, smoke.Payload.TemplateVMID = "pve2", 9201
	d.s.must(d.images.Smokes.SaveSmoke(ctx, smoke))
	draft := d.draft()
	if draft.SiteFile == nil {
		t.Fatal(draft.Problems)
	}
	if ok, err := d.start(draft.SiteFile, draft.Commitment); !ok || err != nil {
		t.Fatalf("reviewed site: %v", err)
	}
	config := runners.DefaultConfig()
	config.Name, config.Organization, config.ServiceID, config.FlavorID, config.Max = "build", "acme", "compute", "small", 2
	binding := runners.Binding{ProjectID: "p", Organization: config.Organization, Group: config.Group, AdminVerified: true, PrivateOnly: true,
		InstallationID: 1, GroupID: 1, GrantRevision: "v1", CheckedAt: time.Now()}
	h := d.s.h
	for _, want := range []string{"pve2", "pve1"} {
		admission, err := h.runnerGate.ResolveRunner(ctx, "p", "", config, binding)
		if err != nil || admission.Candidate.Node != want {
			t.Fatalf("runner: got %q, %v; want %q", admission.Candidate.Node, err, want)
		}
		h.esSvc.ClosedNodes = func(context.Context, string) ([]string, error) { return []string{"pve2"}, nil }
	}
}

func TestClosedNodeServerAndKamajiPlacement(t *testing.T) {
	ctx := t.Context()
	d := twoNodeSite(t)
	d.provider.Config["templates"] = map[string]any{"debian": map[string]any{"vmid": 9000, "node": "pve1"}}
	d.saveProvider()
	d.pve["nodes/pve1/qemu/9000/config"] = `{"template":1,"scsi0":"shared:base-9000-disk-0,size=10G"}`
	d.pve["storage"] = `[{"storage":"fast","type":"lvmthin","content":"images"},{"storage":"shared","type":"nfs","content":"images"}]`
	d.pve["cluster/sdn/vnets"] = `[{"vnet":"v1","zone":"z1"}]`
	d.pve["cluster/sdn/zones"] = `[{"zone":"z1","type":"simple","dhcp":"dnsmasq"}]`
	d.pve["cluster/firewall/groups"] = `[{"group":"web","comment":"st:p:web"}]`
	h := d.s.h
	_, err := h.cloud.Insert(ctx, &cloud.CloudResource{ServiceID: "compute", ProjectID: "p", Type: cloud.TypeNetwork, ExternalID: "net", Data: map[string]any{"network": map[string]any{"vnet": "v1"}}})
	d.s.must(err)
	var closed []string
	h.esSvc.ClosedNodes = func(context.Context, string) ([]string, error) { return closed, nil }
	es, err := h.esSvc.Get(ctx, "compute")
	d.s.must(err)
	ks := kamaji.NewWithAPI(&teardownKube{}, kamaji.Config{}, "k8s")
	for _, want := range []string{"pve2", "pve1"} {
		t.Run("server/"+want, func(t *testing.T) {
			data := map[string]any{"name": "web", "imageId": "debian", "flavorId": "small", "networkIds": []any{"net"}, "securityGroupNames": []any{"web"}}
			plan, _, release, err := h.pvePlanServer(ctx, nil, &Project{ID: "p", Status: StatusEnabled}, es, data, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			if plan.Req.TargetNode != want {
				t.Fatalf("got %s, want %s", plan.Req.TargetNode, want)
			}
		})
		t.Run("kamaji/"+want, func(t *testing.T) {
			capacity, err := h.kamajiSnapshot(ctx, ks, es, "fast")
			if err != nil {
				t.Fatal(err)
			}
			placed, err := capacity.placeNew(placeGroup("workers", 1, "pve1=9200,pve2=9201", nil), nil, 1, false)
			if err != nil || placed[want] != 1 {
				t.Fatalf("got %v, %v; want %s", placed, err, want)
			}
		})
		closed = []string{"pve2"}
	}
}
