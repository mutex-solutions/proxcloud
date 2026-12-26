//go:build integration

package integration

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/admin"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/lock"
	"github.com/mutex-solutions/proxcloud/internal/platform/pveflavor"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// gpuRig is scaleRig on a site that gives Kubernetes nodes GPUs: two Proxmox nodes, a mapping of RTX 3090 with three cards on pve1
// and one on pve2, and the node image with the driver on both.
type gpuRig struct {
	*scaleRig
	mu        sync.Mutex
	cards     map[string][]string       // mapping → "<node> <bus>"
	hostpci   map[string]map[string]int // node → vmid → how many cards of k8s-nvidia-3090 it has
	templates map[string]string         // "<node>=<vmid>" → its Kubernetes version
	acls      []string                  // the rows on mappings that are there
	forbid    string                    // the path of the rows that Proxmox refuses, or the start of it
	reads     func()                    // runs once, before the next read of the mappings
	names     map[string]string         // node → what it calls its cards, "GeForce RTX 3090" without an entry
}

const (
	gpu1 = `{"name":"gpu","flavorId":"g1","count":1,"rootVolumeGiB":60}`
	cpu1 = `{"name":"workers","flavorId":"s2-medium","count":1,"rootVolumeGiB":30}`
	cpu2 = `{"name":"workers","flavorId":"s2-medium","count":2,"rootVolumeGiB":30}`
)

func gpuGroup(name, flavor string, count int) string {
	return fmt.Sprintf(`{"name":%q,"flavorId":%q,"count":%d,"rootVolumeGiB":60}`, name, flavor, count)
}

func newGPURig(t *testing.T, quota pgdoc.M) *gpuRig {
	t.Helper()
	r := &gpuRig{scaleRig: newScaleRig(t, quota), hostpci: map[string]map[string]int{},
		cards:     map[string][]string{"k8s-nvidia-3090": {"pve1 16", "pve1 17", "pve1 18", "pve2 16"}},
		templates: map[string]string{"pve1=9500": "1.35.10", "pve2=9501": "1.35.10"}}
	r.pve2 = true
	r.pin(kamaji.GPUChartVersion)
	r.set("externalService", "k8s", pgdoc.M{"config.cluster.gpuNodeGroups": true, "config.cluster.rootVolumeGiB": 30,
		"config.cluster.versions": pgdoc.M{"1.35.10": "pve1=9200,pve2=9201", "1.36.3": "pve1=9200,pve2=9201"}})
	r.gpus(pgdoc.M{"k8s-nvidia-3090": pgdoc.M{"alias": "nvidia-3090", "kubernetes": true}})
	r.geForce(true)
	for _, f := range []pveflavor.Flavor{{Slug: "g1", GPUModel: "NVIDIA_3090", GPUCount: 1}, {Slug: "g2", GPUModel: "nvidia-3090", GPUCount: 2},
		{Slug: "amd", GPUModel: "amd-mi300", GPUCount: 1}, {Slug: "g4090", GPUModel: "nvidia-4090", GPUCount: 1}} {
		r.flavor(f)
	}
	r.site = r.answer
	r.acl = func(path, role, token string, del bool) error {
		r.mu.Lock()
		defer r.mu.Unlock()
		row := path + " " + role + " " + token
		switch {
		case !strings.HasPrefix(path, "/mapping/"):
		case r.forbid != "" && strings.HasPrefix(path, r.forbid):
			return errors.New("Permission check failed")
		case del:
			r.acls = slices.DeleteFunc(r.acls, func(a string) bool { return a == row })
		default:
			r.acls = append(r.acls, row)
		}
		return nil
	}
	r.h.SetNodesGetGPUs(platformlife.NewStore(r.db, nil).NodesGetGPUs)
	saved := platformlife.Current
	t.Cleanup(func() { platformlife.Current = saved })
	r.pins(5)
	return r
}

// pins makes this release pin the build pc.<build> of the Cluster API provider for Proxmox.
func (r *gpuRig) pins(build int) {
	r.t.Helper()
	cur, err := platformlife.Current()
	if err != nil {
		r.t.Fatal(err)
	}
	b := *cur.BOM
	b.Images.CAPMOX = fmt.Sprintf("example.org/capmox:v0.9.2-pc.%d@sha256:1", build)
	platformlife.Current = func() (platformlife.Embedded, error) { return platformlife.Embedded{SHA256: cur.SHA256, BOM: &b}, nil }
}

func (r *gpuRig) flavor(f pveflavor.Flavor) {
	r.t.Helper()
	f.VCPUs, f.RAMMb, f.DiskGb, f.Active = max(f.VCPUs, 4), max(f.RAMMb, 8192), 30, true
	if err := pveflavor.New(r.db).Save(context.Background(), &f); err != nil {
		r.t.Fatal(err)
	}
}

func (r *gpuRig) gpus(m pgdoc.M) {
	r.t.Helper()
	r.set("externalService", "pve", pgdoc.M{"config.gpus": m})
}

// geForce is the operator's switch for GeForce cards, nil for one that nobody has touched.
func (r *gpuRig) geForce(on any) {
	r.t.Helper()
	r.set("externalService", "pve", pgdoc.M{"config.nvidiaDriver": pgdoc.M{"geforce": on}})
}

// offer is what the operator has closed on the Kubernetes provider, nil for nothing.
func (r *gpuRig) offer(names any) {
	r.t.Helper()
	r.set("externalService", "k8s", pgdoc.M{"config.notOffered": names})
}

func (r *gpuRig) answer(path string) (string, bool) {
	if f := r.reads; f != nil && path == "/cluster/mapping/pci" {
		r.reads = nil
		f()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	switch {
	case path == "/cluster/mapping/pci":
		var rows []string
		for _, id := range slices.Sorted(maps.Keys(r.cards)) {
			var entries []string
			for _, card := range r.cards[id] {
				node, bus, _ := strings.Cut(card, " ")
				entries = append(entries, fmt.Sprintf(`"node=%s,path=0000:%[2]s:00.0,id=10de:2204,iommugroup=%[2]s,description=proxcloud socket=0 at=pci0000:00/0000:%[2]s:00.0 peers=none"`, node, bus))
			}
			rows = append(rows, fmt.Sprintf(`{"id":%q,"checks":[],"map":[%s]}`, id, strings.Join(entries, ",")))
		}
		return "[" + strings.Join(rows, ",") + "]", true
	case strings.HasPrefix(path, "/nodes/") && strings.HasSuffix(path, "/hardware/pci"):
		node := strings.Split(path, "/")[2]
		name, named := r.names[node]
		if !named {
			name = "GA102 [GeForce RTX 3090]"
		}
		var rows []string
		for _, cards := range r.cards {
			for _, card := range cards {
				if at, bus, _ := strings.Cut(card, " "); at == node {
					rows = append(rows, fmt.Sprintf(`{"id":"0000:%s:00.0","device_name":%q}`, bus, name))
				}
			}
		}
		return "[" + strings.Join(rows, ",") + "]", true
	case strings.HasPrefix(path, "/nodes/") && strings.HasSuffix(path, "/config"):
		p := strings.Split(path, "/")
		n, ok := r.hostpci[p[2]][p[4]]
		if !ok {
			return "", false
		}
		var devs []string
		for i := range n {
			devs = append(devs, fmt.Sprintf(`"hostpci%d":"mapping=k8s-nvidia-3090,pcie=1"`, i))
		}
		return "{" + strings.Join(devs, ",") + "}", true
	}
	return "", false
}

// sees brings the rows of /cluster/resources up to date with templates and hostpci. A VM is named and tagged as the node of
// group gpu of the cluster id.
func (r *gpuRig) sees(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.vms = ""
	for _, pin := range slices.Sorted(maps.Keys(r.templates)) {
		node, vmid, _ := strings.Cut(pin, "=")
		v := r.templates[pin]
		r.vms += fmt.Sprintf(`,{"type":"qemu","template":1,"vmid":%s,"node":%q,"pool":"pc-templates","name":"ubuntu-2604-nvidia-kube-v%s","tags":"pc-k8s;pc-k8s-%s;pc-k8s-os-ubuntu-2604-nvidia;pc-v-202612250000"}`,
			vmid, node, v, strings.ReplaceAll(v, ".", "-"))
	}
	for node, vms := range r.hostpci {
		for vmid := range vms {
			r.vms += fmt.Sprintf(`,{"type":"qemu","vmid":%s,"node":%q,"pool":"pc-p1","status":"running","maxmem":8589934592,"maxcpu":4,"name":"%s-gpu-%[2]s-x-%[1]s","tags":"proxcloud;pc-k8s-%[3]s"}`, vmid, node, id)
		}
	}
}

func (r *gpuRig) ok(what string, code int, body string) {
	r.t.Helper()
	if code != http.StatusOK {
		r.t.Fatalf("%s: %d %s", what, code, body)
	}
}

func (r *gpuRig) refused(what string, code int, body, text string) {
	r.t.Helper()
	if code != http.StatusConflict || !strings.Contains(body, text) {
		r.t.Errorf("%s: %d %s, want 409 %q", what, code, body, text)
	}
}

// group is a node group of the cluster's live values.
func (r *gpuRig) group(id, name string) map[string]any {
	r.t.Helper()
	groups, _ := r.values(id)["nodeGroups"].([]any)
	for _, raw := range groups {
		if g := raw.(map[string]any); g["name"] == name {
			return g
		}
	}
	return nil
}

func (r *gpuRig) upgrade(rowID, version string) (int, string) {
	r.t.Helper()
	return r.call(http.MethodPost, "/project/p1/cloud/"+rowID+"/action", fmt.Sprintf(`{"action":"UPGRADE","data":{"version":%q}}`, version))
}

func threeCards(count int, taint bool) map[string]any {
	return map[string]any{"mapping": "k8s-nvidia-3090", "count": float64(count), "model": "nvidia-3090", "taint": taint}
}

// The flavor is all that a customer picks: the portal finds the image and the mapping, tags the nodes, lets the cluster's
// token use the mapping, and says on the cluster what its nodes have.
func TestGPUNodeGroupCreate(t *testing.T) {
	r := newGPURig(t, nil)
	r.sees("")
	rowID, id, code, body := r.make("a", cpu1+`,{"name":"gpu","flavorId":"g2","autoscale":true,"min":1,"max":1,"rootVolumeGiB":60,"imageVariant":"mine"}`)
	r.ok("create", code, body)
	g := r.group(id, "gpu")
	if !reflect.DeepEqual(g["machineGPUs"], any(threeCards(2, true))) || g["imageVariant"] != "nvidia" || g["machineImageId"] != "pve1=9500,pve2=9501" {
		t.Errorf("values: %v", g)
	}
	if tags := fmt.Sprint(g["machineTags"]); !strings.Contains(tags, "g-nvidia-3090x2") || !strings.Contains(tags, "fl-g2") || !strings.Contains(tags, "pc-k8s-"+id) {
		t.Errorf("tags: %s", tags)
	}
	if !reflect.DeepEqual(g["machinePlacement"], any(map[string]any{"pve1": 1.0})) {
		t.Errorf("two cards of one node are on pve1 alone, placed %v", g["machinePlacement"])
	}
	if w := r.group(id, "workers"); w["machineGPUs"] != nil || w["imageVariant"] != nil {
		t.Errorf("the group beside it: %v", w)
	}
	if want := []string{"/mapping/pci/k8s-nvidia-3090 PVEMappingUser capmox@pve!" + id}; !slices.Equal(r.acls, want) {
		t.Errorf("rows %v, want %v", r.acls, want)
	}
	cr, err := cloud.NewRepo(r.db).FindByID(context.Background(), rowID)
	if err != nil {
		t.Fatal(err)
	}
	row := cr.Data["cluster"].(map[string]any)["node_groups"].([]any)
	if gpu := row[1].(map[string]any); gpu["gpu_model"] != "nvidia-3090" || gpu["gpu_count"] != 2.0 || row[0].(map[string]any)["gpu_model"] != nil {
		t.Errorf("row: %v", row)
	}

	// Alone in a cluster its nodes take every pod. That stays so when a group without GPUs comes: the taint is part of the nodes.
	rowID, id, code, body = r.make("b", gpu1)
	r.ok("a cluster of GPU nodes alone", code, body)
	if g := r.group(id, "gpu"); !reflect.DeepEqual(g["machineGPUs"], any(threeCards(1, false))) {
		t.Errorf("alone: %v", g["machineGPUs"])
	}
	before := r.group(id, "gpu")
	code, body = r.edit(rowID, gpu1+","+cpu1)
	r.ok("a group without GPUs beside it", code, body)
	if g := r.group(id, "gpu"); !reflect.DeepEqual(g, before) {
		t.Errorf("another group changed the GPU group:\n%v\n%v", g, before)
	}
	code, body = r.edit(rowID, gpu1)
	r.ok("and away again: nothing keeps pods off", code, body)

	// Without the management cluster the cards of servers still show, and none is offered for a node.
	r.set("project", "p1", pgdoc.M{"gpuCapacityVisible": true})
	r.kube.listErr = errors.New("away")
	if code, body := r.callOn("pve", http.MethodGet, "/project/p1/gpu-capacity", ""); code != http.StatusOK || !strings.Contains(body, `"kubernetes":{"available":0,"total":4,"maxPerServer":0}`) ||
		!strings.Contains(body, "GPU capacity for Kubernetes nodes is currently unavailable.") {
		t.Errorf("capacity without the clusters: %d %s", code, body)
	}
	r.kube.listErr = nil
	// What a console asks before it offers a size.
	if code, body := r.callOn("pve", http.MethodPost, "/project/p1/cloud/action", `{"action":"LIST_FLAVORS"}`); code != http.StatusOK ||
		!strings.Contains(body, `"gpuFor":["kubernetes"]`) || strings.Count(body, `"gpuFor"`) != 4 || strings.Count(body, `"gpuFor":[]`) != 2 {
		t.Errorf("LIST_FLAVORS: %d %s", code, body)
	}
	if code, body := r.callOn("pve", http.MethodGet, "/project/p1/gpu-capacity", ""); code != http.StatusOK || !strings.Contains(body, `"kubernetes":{"available":1,"total":4,"maxPerServer":1}`) {
		t.Errorf("three cards are held for nodes that are not made yet: %d %s", code, body)
	}
}

// Each reason a new group is refused for, with the site put right again after it. Nothing is made or changed.
func TestGPUNodeGroupRefusals(t *testing.T) {
	r := newGPURig(t, nil)
	r.sees("")
	rowID, id, code, body := r.make("a", cpu1)
	r.ok("a cluster without GPUs", code, body)
	k8s := func(fields pgdoc.M) func() { return func() { r.set("externalService", "k8s", fields) } }
	mapping := pgdoc.M{"k8s-nvidia-3090": pgdoc.M{"alias": "nvidia-3090", "kubernetes": true}}
	templates := func(m map[string]string) func() { return func() { r.templates = m; r.sees("") } }
	both := maps.Clone(r.templates)
	// installed makes the provider the one of a managed platform that a BOM of this repository, "" = this release's, installed.
	mustInsert(t, r.db, platformlife.InstallationCollection, pgdoc.M{"_id": "pi-1"})
	installed := func(bom string) func() {
		return func() {
			cur, err := platformlife.Current()
			if err != nil {
				t.Fatal(err)
			}
			sha := cur.SHA256
			if bom != "" {
				raw, err := os.ReadFile("../../" + bom)
				if err != nil {
					t.Fatal(err)
				}
				sha = fmt.Sprintf("%x", sha256.Sum256(raw))
			}
			r.set(platformlife.InstallationCollection, "pi-1", pgdoc.M{"status": pgdoc.M{"bom": pgdoc.M{"sha256": sha}}})
			r.set("externalService", "k8s", pgdoc.M{"config.platformInstallationId": "pi-1"})
		}
	}
	for _, tc := range []struct {
		name, group, text string
		wrong, right      func()
	}{
		{"the release pins an old build", gpu1, "to v0.9.2-pc.5 or later: an older one makes the nodes without their GPUs", func() { r.pins(4) }, func() { r.pins(5) }},
		{"the platform runs an old build", gpu1, "to v0.9.2-pc.5 or later", installed("deploy/platform/previous/0.17.1.yaml"), k8s(pgdoc.M{"config.platformInstallationId": nil})},
		{"the platform is gone", gpu1, "to v0.9.2-pc.5 or later", k8s(pgdoc.M{"config.platformInstallationId": "gone"}), k8s(pgdoc.M{"config.platformInstallationId": nil})},
		{"the switch is off", gpu1, "are not turned on", k8s(pgdoc.M{"config.cluster.gpuNodeGroups": false}), k8s(pgdoc.M{"config.cluster.gpuNodeGroups": true})},
		{"the switch is a word", gpu1, "are not turned on", k8s(pgdoc.M{"config.cluster.gpuNodeGroups": "true"}), k8s(pgdoc.M{"config.cluster.gpuNodeGroups": true})},
		{"shared workers", gpu1, "its clusters share their worker network",
			k8s(pgdoc.M{"config.cluster.sharedWorkers": pgdoc.M{"pool": "w", "bridge": "v1", "gateway": "10.100.0.1", "prefix": 24, "first": "10.100.0.10", "last": "10.100.0.90"}}), k8s(pgdoc.M{"config.cluster.sharedWorkers": nil})},
		{"no image", gpu1, "for Kubernetes 1.35.10 is not ready", templates(map[string]string{"pve1=9500": "1.36.3"}), templates(both)},
		{"a pin on a template that is gone", gpu1, "that the operator chose for Kubernetes 1.35.10 cannot be used",
			k8s(pgdoc.M{"config.cluster.imageVariants": pgdoc.M{"nvidia": pgdoc.M{"1.35.10": "pve1=9500,pve2=9777"}}}), k8s(pgdoc.M{"config.cluster.imageVariants": pgdoc.M{}})},
		{"a pin on the plain image", gpu1, "cannot be used",
			k8s(pgdoc.M{"config.cluster.imageVariants": pgdoc.M{"nvidia": pgdoc.M{"1.35.10": "pve1=9200"}}}), k8s(pgdoc.M{"config.cluster.imageVariants": pgdoc.M{}})},
		{"a pin that is no line", gpu1, "cannot be used",
			k8s(pgdoc.M{"config.cluster.imageVariants": pgdoc.M{"nvidia": pgdoc.M{"1.35.10": "pve1=9500,9501"}}}), k8s(pgdoc.M{"config.cluster.imageVariants": pgdoc.M{}})},
		{"not NVIDIA", gpuGroup("gpu", "amd", 1), "only NVIDIA ones are", func() {}, func() {}},
		{"no cards for nodes", gpuGroup("gpu", "g4090", 1), "no nvidia-4090 GPUs for Kubernetes nodes", func() {}, func() {}},
		{"cards for servers only", gpu1, "no nvidia-3090 GPUs for Kubernetes nodes", func() { r.gpus(pgdoc.M{"k8s-nvidia-3090": pgdoc.M{"alias": "nvidia-3090"}}) }, func() { r.gpus(mapping) }},
		{"more than there are", gpuGroup("gpu", "g1", 5), "only 4 of 5 new workers can get their GPUs (1 x nvidia-3090", func() {}, func() {}},
		{"two cards on one node", gpuGroup("gpu", "g2", 2), "only 1 of 2 new workers can get their GPUs (2 x nvidia-3090", func() {}, func() {}},
		{"an entry that spoils its node", gpuGroup("gpu", "g1", 2), "only 1 of 2 new workers can get their GPUs",
			func() { r.cards["other"] = []string{"pve1 17"} }, func() { delete(r.cards, "other") }},
		{"a card that a VM has", gpuGroup("gpu", "g1", 4), "only 3 of 4 new workers can get their GPUs",
			func() { r.hostpci = map[string]map[string]int{"pve1": {"700": 1}}; r.sees("elsewhere") }, func() { r.hostpci = nil; r.sees("") }},
		{"a card that a server being built was given before the mapping was marked", gpuGroup("gpu", "g1", 4), "only 3 of 4 new workers can get their GPUs", func() {
			mustInsert(t, r.db, "pveQuotaReservation", pgdoc.M{"_id": "b", "serviceId": "pve", "projectId": "p2", "node": "pve1", "gpuMappings": []string{"k8s-nvidia-3090"},
				"createdAt": time.Now().UTC(), "expiresAt": "2999-01-01T00:00:00Z"})
		}, func() {
			if _, err := r.db.C("pveQuotaReservation").DeleteByID(context.Background(), "b"); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		tc.wrong()
		before := r.values(id)
		_, _, code, body := r.make("b", cpu1+","+tc.group)
		r.refused(tc.name+", at a create", code, body, tc.text)
		code, body = r.edit(rowID, cpu1+","+tc.group)
		r.refused(tc.name+", at an edit", code, body, tc.text)
		if !reflect.DeepEqual(r.values(id), before) || len(r.kube.apps) != 1 {
			t.Errorf("%s: a refused request changed something", tc.name)
		}
		code, body = r.edit(rowID, cpu1)
		r.ok(tc.name+": the group without GPUs", code, body)
		tc.right()
	}

	// The chart: the cluster's own, which the customer moves, and the provider's.
	r.pin("0.3.2")
	_, old, code, body := r.make("old", cpu1)
	r.ok("a cluster on the chart before", code, body)
	_, _, code, body = r.make("c", gpu1)
	r.refused("a provider on the chart before", code, body, "need platform version 0.3.3, and this Kubernetes service offers 0.3.2")
	r.pin(kamaji.GPUChartVersion)
	cr, err := cloud.NewRepo(r.db).FindByServiceIDAndExternalID(context.Background(), "k8s", old)
	if err != nil {
		t.Fatal(err)
	}
	code, body = r.edit(cr.ID, cpu1+","+gpu1)
	r.refused("a cluster on the chart before", code, body, "Apply the platform update on the cluster page")

	// The operator's pin wins over the newest template, and a row on the mapping that Proxmox refuses changes nothing.
	k8s(pgdoc.M{"config.cluster.imageVariants": pgdoc.M{"nvidia": pgdoc.M{"1.35.10": "pve1=9500"}}})()
	r.templates["pve1=9700"] = "1.35.10"
	r.sees("")
	r.cards["k8s-nvidia-4090"] = []string{"pve1 30"}
	r.gpus(pgdoc.M{"k8s-nvidia-3090": mapping["k8s-nvidia-3090"], "k8s-nvidia-4090": pgdoc.M{"alias": "nvidia-4090", "kubernetes": true}})
	two := cpu1 + "," + gpu1 + "," + gpuGroup("other", "g4090", 1)
	before := r.values(id)
	for _, path := range []string{"/mapping/", "/mapping/pci/k8s-nvidia-4090"} { // the second time the row on the other mapping was written
		r.forbid = path
		code, body = r.edit(rowID, two)
		r.refused("no right to grant "+path, code, body, "must first let the portal give this cluster's Proxmox token the GPUs. The node groups were not changed")
		if !reflect.DeepEqual(r.values(id), before) || len(r.acls) != 0 {
			t.Errorf("a refused grant of %s changed the cluster, or left %v", path, r.acls)
		}
	}
	r.forbid = ""
	installed("")() // a managed platform that this release installed, for a change
	code, body = r.edit(rowID, cpu1+","+gpu1)
	r.ok("with a pin", code, body)
	r.forbid = "/mapping/pci/k8s-nvidia-4090"
	code, body = r.edit(rowID, two)
	r.refused("no right for a second group", code, body, "must first let the portal")
	r.forbid = ""
	if g := r.group(id, "gpu"); g["machineImageId"] != "pve1=9500" {
		t.Errorf("image %v, want the operator's pin", g["machineImageId"])
	}
	if want := []string{"/mapping/pci/k8s-nvidia-3090 PVEMappingUser capmox@pve!" + id}; !slices.Equal(r.acls, want) {
		t.Errorf("rows %v, want %v", r.acls, want)
	}
	code, body = r.edit(rowID, cpu2+","+gpu1)
	r.ok("another edit", code, body)
	if len(r.acls) != 1 {
		t.Errorf("an edit without a new GPU group wrote rows: %v", r.acls)
	}
}

// An operator gives the flavor a second card and more memory under its name, then the model another mapping: the next edit of
// another group, also one that goes by an old row, leaves every value of the GPU group as it is, and with it the names of
// its templates. A new group gets the new numbers.
func TestGPUNodeGroupKeepsWhatItRuns(t *testing.T) {
	r := newGPURig(t, nil)
	r.sees("")
	rowID, id, code, body := r.make("a", cpu1+","+gpu1)
	r.ok("create", code, body)
	before := r.group(id, "gpu")
	same := func(what string) {
		t.Helper()
		if g := r.group(id, "gpu"); !reflect.DeepEqual(g, before) {
			t.Errorf("%s changed the GPU group:\n%v\n%v", what, g, before)
		}
	}
	r.flavor(pveflavor.Flavor{Slug: "g1", GPUModel: "nvidia-3090", GPUCount: 2, RAMMb: 16384, VCPUs: 8})
	code, body = r.edit(rowID, cpu2+","+gpu1)
	r.ok("the plain group resized after the flavor changed", code, body)
	same("a flavor with two cards")

	// A row from before the group: the live values say that it is there.
	cr, err := cloud.NewRepo(r.db).FindByID(context.Background(), rowID)
	if err != nil {
		t.Fatal(err)
	}
	cl := maps.Clone(cr.Data["cluster"].(map[string]any))
	cl["node_groups"] = cl["node_groups"].([]any)[:1]
	r.set("cloudResource", rowID, pgdoc.M{"data.cluster": cl})
	code, body = r.edit(rowID, cpu1+","+gpu1)
	r.ok("an edit beside an old row", code, body)
	same("an old row")

	r.cards["k8s-new"] = []string{"pve2 40", "pve2 41"}
	r.gpus(pgdoc.M{"k8s-nvidia-3090": pgdoc.M{"alias": "nvidia-3090-old", "kubernetes": true}, "k8s-new": pgdoc.M{"alias": "nvidia-3090", "kubernetes": true}})
	code, body = r.edit(rowID, cpu2+","+strings.Replace(gpu1, `,"rootVolumeGiB":60`, "", 1)+","+gpuGroup("more", "g1", 1))
	r.ok("a new group after the model changed its mapping", code, body)
	same("a model with another mapping, and no disk in the request")
	if g := r.group(id, "more"); !reflect.DeepEqual(g["machineGPUs"], any(map[string]any{"mapping": "k8s-new", "count": 2.0, "model": "nvidia-3090", "taint": true})) || g["machineMemoryMiB"] != 16384.0 {
		t.Errorf("the new group: %v", g)
	}
	// The disk is the customer's.
	code, body = r.edit(rowID, cpu2+","+strings.Replace(gpu1, "60", "80", 1)+","+gpuGroup("more", "g1", 1))
	r.ok("a larger disk", code, body)
	if g := r.group(id, "gpu"); !reflect.DeepEqual(g["machineRootVolume"], any(map[string]any{"diskSize": 80.0})) || !reflect.DeepEqual(g["machineGPUs"], before["machineGPUs"]) {
		t.Errorf("a larger disk: %v", g)
	}

	// The other way round: a flavor that a plain group runs gets a card. Its nodes work, and stay.
	plain := r.group(id, "workers")
	r.flavor(pveflavor.Flavor{Slug: "s2-medium", VCPUs: 2, RAMMb: 4096, GPUModel: "nvidia-3090", GPUCount: 1})
	both := strings.Replace(gpu1, "60", "80", 1) + "," + gpuGroup("more", "g1", 1)
	code, body = r.edit(rowID, cpu2+","+both)
	r.ok("the plain group on a flavor that got a card", code, body)
	if g := r.group(id, "workers"); g["machineGPUs"] != nil || !reflect.DeepEqual(g["machineTags"], plain["machineTags"]) || g["machineImageId"] != plain["machineImageId"] {
		t.Errorf("a plain group became one with GPUs: %v", g)
	}

	// A flavor change needs a new group: from a GPU, to one, between two.
	for what, groups := range map[string]string{
		"from a GPU": cpu2 + "," + strings.Replace(both, `"gpu","flavorId":"g1"`, `"gpu","flavorId":"s2-big"`, 1),
		"between":    cpu2 + "," + strings.Replace(both, `"gpu","flavorId":"g1"`, `"gpu","flavorId":"g2"`, 1),
		"to a GPU":   strings.Replace(cpu2, "s2-medium", "g1", 1) + "," + both,
	} {
		code, body := r.edit(rowID, groups)
		r.refused(what, code, body, "cannot change its flavor from or to one with a GPU")
	}
	code, body = r.edit(rowID, both)
	r.refused("the last group without GPUs taken away", code, body, "DNS and add-ons need a node group without GPUs")
}

// With every card in use, the switch off and a limit that is below what runs, only a request for more cards is refused.
func TestGPUNodeGroupOnlyNewDemandIsJudged(t *testing.T) {
	r := newGPURig(t, pgdoc.M{"gpu": pgdoc.M{"*": 4}})
	r.templates["pve1=9600"], r.templates["pve2=9601"] = "1.36.3", "1.36.3"
	r.sees("")
	gpu := func(min, max int) string {
		return fmt.Sprintf(`{"name":"gpu","flavorId":"g1","autoscale":true,"min":%d,"max":%d,"rootVolumeGiB":60}`, min, max)
	}
	rowID, id, code, body := r.make("a", cpu1+","+gpu(1, 4))
	r.ok("up to every card", code, body)
	if g := kamaji.GroupPlacements(r.values(id))[1]; !maps.Equal(g.PlacementMax, map[string]int{"pve1": 3, "pve2": 1}) {
		t.Fatalf("shares of the maximum %v", g.PlacementMax)
	}
	r.set("externalService", "k8s", pgdoc.M{"config.cluster.gpuNodeGroups": false})
	r.quota(pgdoc.M{"gpu": pgdoc.M{"*": 1}})
	r.hostpci = map[string]map[string]int{"pve1": {"701": 1, "702": 1, "703": 1}, "pve2": {"704": 1}}
	r.sees(id)
	code, body = r.edit(rowID, cpu1+","+gpu(1, 4)+","+gpuGroup("more", "g1", 1))
	r.refused("one more group", code, body, "are not turned on")
	for _, edit := range [][2]string{{"the plain group", gpu(1, 4)}, {"a minimum within the maximum", gpu(3, 4)}, {"a lower maximum", gpu(1, 2)}} {
		code, body := r.edit(rowID, cpu2+","+edit[1])
		r.ok(edit[0], code, body)
	}
	code, body = r.upgrade(rowID, "1.36.3")
	r.ok("an upgrade", code, body)
	if g := r.group(id, "gpu"); g["machineImageId"] != "pve1=9600,pve2=9601" || !reflect.DeepEqual(g["machineGPUs"], any(threeCards(1, true))) {
		t.Errorf("after the upgrade: %v", g)
	}
	r.quota(pgdoc.M{"gpu": pgdoc.M{"*": 2}})
	code, body = r.edit(rowID, cpu2+","+gpu(1, 3))
	r.refused("a higher maximum over the limit", code, body, "GPU quota exceeded for nvidia-3090")
	r.quota(pgdoc.M{})
	code, body = r.edit(rowID, cpu2+","+gpu(1, 5))
	r.refused("a higher maximum than there are cards", code, body, "can get their GPUs")
	code, body = r.edit(rowID, cpu2)
	r.ok("the GPU group removed", code, body)

	// The platform update can also come between the check of an edit and its write: nothing is granted then, or written.
	r.pin(kamaji.GPUChartVersion)
	r.hostpci = nil
	r.sees("")
	r.set("externalService", "k8s", pgdoc.M{"config.cluster.gpuNodeGroups": true})
	rowID, id, code, body = r.make("c", cpu1)
	r.ok("a cluster without GPUs", code, body)
	r.pin("0.3.2")
	acls := len(r.acls)
	r.reads = func() {
		if code, body := r.call(http.MethodPost, "/project/p1/cloud/"+rowID+"/action", `{"action":"APPLY_PLATFORM_UPDATE","data":{}}`); code != http.StatusOK {
			t.Errorf("back to 0.3.2 without GPUs: %d %s", code, body)
		}
	}
	code, body = r.edit(rowID, cpu1+","+gpu1)
	r.refused("a group on a chart that ignores its GPUs", code, body, "need platform version 0.3.3, and this Kubernetes service offers 0.3.2")
	if r.group(id, "gpu") != nil || len(r.acls) != acls {
		t.Errorf("the refused group left %v, rows %v", r.group(id, "gpu"), r.acls)
	}
	r.pin(kamaji.GPUChartVersion)

	// An older chart would replace the nodes by ones without a card.
	r.hostpci = nil
	r.sees("")
	r.set("externalService", "k8s", pgdoc.M{"config.cluster.gpuNodeGroups": true})
	rowID, id, code, body = r.make("b", cpu1+","+gpu1)
	r.ok("another cluster", code, body)
	r.pin("0.3.2")
	if code, body := r.call(http.MethodPost, "/project/p1/cloud/"+rowID+"/action", `{"action":"APPLY_PLATFORM_UPDATE","data":{}}`); code != http.StatusConflict || !strings.Contains(body, "node groups with GPUs need chart 0.3.3") {
		t.Errorf("back to 0.3.2: %d %s", code, body)
	}
}

// What the operator has not opened: node groups with GPUs at this location, and GeForce cards. Both are asked for a new group and
// for more nodes of one that is there. Everything else goes on, and a card that is no GeForce card needs no switch.
func TestGPUNodeGroupGetsWhatTheOperatorOffers(t *testing.T) {
	r := newGPURig(t, nil)
	r.templates["pve1=9600"], r.templates["pve2=9601"] = "1.36.3", "1.36.3"
	r.sees("")
	gpu := func(min, max int) string {
		return fmt.Sprintf(`{"name":"gpu","flavorId":"g1","autoscale":true,"min":%d,"max":%d,"rootVolumeGiB":60}`, min, max)
	}
	fixed := gpuGroup("fixed", "g1", 1)
	rowID, id, code, body := r.make("a", cpu1+","+gpu(1, 2)+","+fixed)
	r.ok("create", code, body)
	const geForce = "gets no nvidia-3090 GPUs: the operator of this site has not turned on the driver image for GeForce cards. Make a node group with another GPU model"
	for _, tc := range []struct {
		name       string
		status     int
		text       string
		shut, open func()
	}{
		{"not offered here", http.StatusForbidden, "are not offered at this location", func() { r.offer([]any{"kubernetes-gpu"}) }, func() { r.offer(nil) }},
		{"GeForce, never asked", http.StatusConflict, geForce, func() { r.geForce(nil) }, func() { r.geForce(true) }},
		{"GeForce, off", http.StatusConflict, geForce, func() { r.geForce(false) }, func() { r.geForce(true) }},
		{"GeForce, a word", http.StatusConflict, geForce, func() { r.geForce("true") }, func() { r.geForce(true) }},
		{"cards without a name", http.StatusConflict, geForce, func() { r.geForce(false); r.names = map[string]string{"pve1": "", "pve2": ""} }, func() { r.geForce(true); r.names = nil }},
		{"a GeForce card among others", http.StatusConflict, geForce, func() { r.geForce(false); r.names = map[string]string{"pve1": "GA102GL [RTX A6000]"} }, func() { r.geForce(true); r.names = nil }},
		{"no host answers", http.StatusServiceUnavailable, "the hosts of the nvidia-3090 GPUs do not answer",
			func() { r.geForce(false); r.away = map[string]bool{"pve1": true, "pve2": true} }, func() { r.geForce(true); r.away = nil }},
	} {
		tc.shut()
		before := r.values(id)
		refused := func(what string, code int, body string) {
			t.Helper()
			if code != tc.status || !strings.Contains(body, tc.text) {
				t.Errorf("%s, %s: %d %s, want %d %q", tc.name, what, code, body, tc.status, tc.text)
			}
		}
		_, _, code, body := r.make("b", cpu1+","+gpu1)
		refused("a new cluster", code, body)
		code, body = r.edit(rowID, cpu1+","+gpu(1, 2)+","+fixed+","+gpuGroup("more", "g1", 1))
		refused("a new group", code, body)
		code, body = r.edit(rowID, cpu1+","+gpu(1, 3)+","+fixed)
		refused("a higher maximum", code, body)
		code, body = r.edit(rowID, cpu1+","+gpu(1, 2)+","+gpuGroup("fixed", "g1", 2))
		refused("a higher count", code, body)
		if !reflect.DeepEqual(r.values(id), before) || len(r.kube.apps) != 1 {
			t.Errorf("%s: a refused request changed something", tc.name)
		}
		if tc.status != http.StatusServiceUnavailable {
			for _, edit := range [][2]string{{"the plain group", cpu2 + "," + gpu(1, 2)}, {"a minimum within the maximum", cpu2 + "," + gpu(2, 2)}, {"a lower maximum", cpu1 + "," + gpu(1, 1)}} {
				code, body := r.edit(rowID, edit[1]+","+fixed)
				r.ok(tc.name+", "+edit[0], code, body)
			}
			rowB, _, code, body := r.make("plain", cpu1)
			r.ok(tc.name+", a cluster without GPUs", code, body)
			code, body = r.upgrade(rowB, "1.36.3")
			r.ok(tc.name+", its upgrade", code, body)
			if code, body := r.call(http.MethodDelete, "/project/p1/cloud/"+rowB, ""); code != http.StatusAccepted {
				t.Fatalf("delete: %d %s", code, body)
			}
		}
		tc.open()
		code, body = r.edit(rowID, cpu1+","+gpu(1, 2)+","+fixed)
		r.ok(tc.name+", open again", code, body)
	}
	r.geForce(false)
	r.names = map[string]string{"pve1": "GA102GL [RTX A6000]", "pve2": "GA102GL [RTX A6000]"}
	code, body = r.edit(rowID, cpu1+","+gpu(1, 3)+","+fixed)
	r.ok("other cards need no switch", code, body)
	r.offer([]any{"kubernetes-gpu"})
	code, body = r.upgrade(rowID, "1.36.3")
	r.ok("the upgrade of a cluster with GPUs where they are not offered", code, body)
	code, body = r.edit(rowID, cpu1)
	r.ok("the GPU groups removed", code, body)
}

// A lower maximum makes no node leave at once. While the nodes above it still run, a higher maximum is new demand all the same: the
// group would keep it after they have left.
func TestGPUNodeGroupRaisedWhileItsNodesLeave(t *testing.T) {
	r := newGPURig(t, nil)
	r.sees("")
	gpu := func(max int) string {
		return cpu1 + fmt.Sprintf(`,{"name":"gpu","flavorId":"g1","autoscale":true,"min":1,"max":%d,"rootVolumeGiB":60}`, max)
	}
	rowID, id, code, body := r.make("a", gpu(3))
	r.ok("create", code, body)
	r.kube.mds = []map[string]any{r.deployed(id, "gpu", 3, 3)}
	r.hostpci = map[string]map[string]int{"pve1": {"701": 1, "702": 1, "703": 1}}
	r.sees(id)
	code, body = r.edit(rowID, gpu(1))
	r.ok("the maximum lowered to 1", code, body)
	if g := kamaji.GroupPlacements(r.values(id))[1]; g.Max != 1 || g.Most() < 3 {
		t.Fatalf("a maximum of %d, %d nodes held; want 1 and at least the 3 that run", g.Max, g.Most())
	}
	for _, tc := range []struct {
		text       string
		status     int
		shut, open func()
	}{
		{"are not offered at this location", http.StatusForbidden, func() { r.offer([]any{"kubernetes-gpu"}) }, func() { r.offer(nil) }},
		{"has not turned on the driver image for GeForce cards", http.StatusConflict, func() { r.geForce(false) }, func() { r.geForce(true) }},
	} {
		tc.shut()
		if code, body := r.edit(rowID, gpu(2)); code != tc.status || !strings.Contains(body, tc.text) {
			t.Errorf("a maximum of 2 while 3 still run: %d %s, want %d %q", code, body, tc.status, tc.text)
		}
		code, body = r.edit(rowID, gpu(1))
		r.ok("the maximum as it is", code, body)
		tc.open()
	}
	code, body = r.edit(rowID, gpu(2))
	r.ok("a maximum of 2 with both open", code, body)
}

// A request that waited for the place lock goes by what the operator has set by then. In the first case he closes the location and then
// opens GeForce cards, for servers, so never both were open. In the second the site cannot give nodes GPUs any more.
func TestGPUNodeGroupThatWaitedGetsWhatIsOfferedNow(t *testing.T) {
	r := newGPURig(t, nil)
	r.sees("")
	rowID, _, code, body := r.make("a", cpu1)
	r.ok("create", code, body)
	for name, call := range map[string]func() (int, string){
		"an edit":   func() (int, string) { return r.edit(rowID, cpu1+","+gpu1) },
		"a cluster": func() (int, string) { _, _, code, body := r.make("b", cpu1+","+gpu1); return code, body },
	} {
		for _, now := range []struct {
			geForce bool // at first
			set     func()
			status  int
			text    string
		}{
			{false, func() { r.offer([]any{"kubernetes-gpu"}); r.geForce(true) }, http.StatusForbidden, "are not offered at this location"},
			{true, func() { r.set("externalService", "k8s", pgdoc.M{"config.cluster.gpuNodeGroups": false}) }, http.StatusConflict, "are not turned on for this Kubernetes service"},
		} {
			r.offer(nil)
			r.geForce(now.geForce)
			release, ok, err := r.h.PlaceLock(context.Background(), "pve")
			if err != nil || !ok {
				t.Fatal(ok, err)
			}
			type answer struct {
				code int
				body string
			}
			done := make(chan answer, 1)
			go func() { code, body := call(); done <- answer{code, body} }()
			select {
			case a := <-done:
				t.Fatalf("%s went past the lock: %d %s", name, a.code, a.body)
			case <-time.After(time.Second):
			}
			now.set()
			release()
			if a := <-done; a.code != now.status || !strings.Contains(a.body, now.text) {
				t.Errorf("%s that waited: %d %s, want %d %q", name, a.code, a.body, now.status, now.text)
			}
			r.set("externalService", "k8s", pgdoc.M{"config.cluster.gpuNodeGroups": true})
		}
	}
}

// The operator pins an image that also names a template without the driver, on a node with free cards. The group keeps the image it
// runs, and does not grow onto that node.
func TestGPUNodeGroupKeepsItsImage(t *testing.T) {
	r := newGPURig(t, nil)
	r.cards["k8s-nvidia-3090"] = []string{"pve1 16", "pve2 16"}
	r.templates = map[string]string{"pve1=9500": "1.35.10"}
	r.sees("")
	rowID, id, code, body := r.make("a", cpu1+","+gpu1)
	r.ok("create", code, body)
	before := r.group(id, "gpu")
	r.set("externalService", "k8s", pgdoc.M{"config.cluster.imageVariants": pgdoc.M{"nvidia": pgdoc.M{"1.35.10": "pve1=9500,pve2=9201"}}})
	code, body = r.edit(rowID, cpu2+","+gpu1)
	r.ok("another group", code, body)
	if g := r.group(id, "gpu"); !reflect.DeepEqual(g, before) {
		t.Errorf("another edit changed the GPU group:\n%v\n%v", g, before)
	}
	code, body = r.edit(rowID, cpu2+","+gpuGroup("gpu", "g1", 2))
	r.refused("one more node", code, body, "only 0 of 1 new workers can get their GPUs")
}

// A worker keeps the card it was promised while its VM is replaced: the VM can be gone between two reads of one placement, or be
// there and have no card yet.
func TestGPUOfAReplacedNodeIsNotGivenAway(t *testing.T) {
	r := newGPURig(t, nil)
	r.cards["k8s-nvidia-3090"] = []string{"pve1 16"}
	r.sees("")
	_, id, code, body := r.make("a", gpu1)
	r.ok("create", code, body)
	const gone = "only 0 of 1 new workers can get their GPUs"
	r.hostpci = map[string]map[string]int{"pve1": {"701": 1}}
	r.sees(id)
	asked := false
	r.onVMs = func() {
		asked = true
		r.mu.Lock()
		r.hostpci = nil
		r.mu.Unlock()
		r.sees(id)
	}
	_, _, code, body = r.make("b", gpu1)
	r.refused("while the VM is deleted", code, body, gone)
	if !asked {
		t.Error("the VM was not deleted between the two reads")
	}
	r.hostpci = map[string]map[string]int{"pve1": {"702": 0}}
	r.sees(id)
	_, _, code, body = r.make("b", gpu1)
	r.refused("while the new VM has no card", code, body, gone)
}

// The delete of a removed group's MachineDeployment failed: it still makes nodes, up to the maximum it carries or to the size it
// asks for, and their GPUs stay out of reach of other clusters, and in the project's quota, until it is gone.
func TestRemovedGPUNodeGroupHoldsItsCardsWhileItsObjectIsThere(t *testing.T) {
	const over = "GPU quota exceeded for nvidia-3090: 3 in use, 1 requested, limit 3"
	r := newGPURig(t, nil)
	r.secondSite()
	r.sees("")
	for name, tc := range map[string]struct {
		group string
		runs  int
		max   any // the annotation for the autoscaler
	}{
		"autoscaled": {`{"name":"gpu","flavorId":"g1","autoscale":true,"min":1,"max":3,"rootVolumeGiB":60}`, 1, "3"},
		"fixed":      {gpuGroup("gpu", "g1", 3), 3, nil},
	} {
		r.resetClusters(t)
		r.quota(pgdoc.M{"gpu": pgdoc.M{"*": 3}})
		rowID, id, code, body := r.make("a", cpu1+","+tc.group)
		r.ok(name, code, body)
		left := r.deployed(id, "gpu", tc.runs, 0)
		left["metadata"].(map[string]any)["annotations"] = map[string]any{kamaji.AnnotationGPUs: "k8s-nvidia-3090:1:nvidia-3090", kamaji.AnnotationMaxSize: tc.max}
		r.kube.mds = []map[string]any{left}
		code, body = r.edit(rowID, cpu1)
		r.ok(name+", removed", code, body)
		if body := r.serverB(); !strings.Contains(body, over) {
			t.Errorf("%s: a server elsewhere: %s", name, body)
		}
		code, body = r.edit(rowID, cpu1+","+gpuGroup("more", "g1", 1))
		r.refused(name+": another group of the same cluster", code, body, over)
		r.quota(pgdoc.M{})
		_, _, code, body = r.make("b", cpu1+","+gpuGroup("gpu", "g1", 2))
		r.refused(name+": another cluster", code, body, "only 1 of 2 new workers can get their GPUs")

		r.kube.mds = nil // a later delete worked
		_, _, code, body = r.make("b", cpu1+","+gpuGroup("gpu", "g1", 2))
		r.ok(name+": once it is gone", code, body)
		r.quota(pgdoc.M{"gpu": pgdoc.M{"*": 3}})
		if body := r.serverB(); strings.Contains(body, "GPU quota exceeded") {
			t.Errorf("%s: a server once it is gone: %s", name, body)
		}
	}
}

// The operator gives the mapping of a running group another model name. The node is billed, and counted in the quota, as the
// model its group was made with: as one GPU, not as one of each name.
func TestGPUNodeOfARenamedModelCountsOnce(t *testing.T) {
	r := newGPURig(t, pgdoc.M{"gpu": pgdoc.M{"*": 2}})
	r.sees("")
	_, id, code, body := r.make("a", cpu1+`,{"name":"gpu","flavorId":"g1","autoscale":true,"min":1,"max":2,"rootVolumeGiB":60}`)
	r.ok("create", code, body)
	r.gpus(pgdoc.M{"k8s-nvidia-3090": pgdoc.M{"alias": "rtx-3090", "kubernetes": true}})
	es, err := externalservice.NewRepo(r.db).FindByID(context.Background(), "pve")
	if err != nil {
		t.Fatal(err)
	}
	var tags []string
	for _, tag := range r.group(id, "gpu")["machineTags"].([]any) {
		tags = append(tags, tag.(string))
	}
	// The row as the sync writes it (pve.ServerSyncProvider.List).
	cfg := pve.VMConfig{"hostpci0": "mapping=k8s-nvidia-3090,pcie=1", "tags": strings.Join(tags, ";")}
	mustInsert(t, r.db, "cloudResource", pgdoc.M{"_id": "w1", "serviceId": "pve", "projectId": "p1", "type": cloud.TypeServer, "externalId": "100",
		"data": pve.ServerData(pve.ClusterResource{VMID: 100, Name: id + "-gpu-pve1-x-y", Node: "pve1", Tags: cfg.Str("tags")}, nil, pve.GPUSpecsFromConfig(cfg, es.PVEGPUAliasOf))})
	if code, body := r.callOn("pve", http.MethodGet, "/project/p1/quota-usage", ""); code != http.StatusOK || !strings.Contains(body, `"usage":{"nvidia-3090":1}`) || !strings.Contains(body, `"reserved":{"nvidia-3090":1}`) {
		t.Errorf("quota usage: %d %s", code, body)
	}
}

// The operator's view of a project's GPU quota has the numbers that the customer reads and the check counts: an autoscaled group at
// its maximum. What cannot be read is no zero.
func TestOperatorSeesTheGPUsOfNodeGroups(t *testing.T) {
	r := newGPURig(t, pgdoc.M{"gpu": pgdoc.M{"nvidia-3090": 3}})
	r.sees("")
	console := admin.NewHandler(admin.NewRepo(r.db), nil, nil, nil, nil, nil, cloud.NewRepo(r.db), nil, nil, nil, "r1", attachIss, attachCid)
	console.SetProjectGPUsHeld(r.h.ProjectGPUsHeld)
	router := chi.NewRouter()
	console.Routes(router)
	sees := func(want string) {
		t.Helper()
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/admin/project/p1/gpu-usage", nil)
		router.ServeHTTP(w, req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{Sub: "op-sub", Issuer: attachIss, Azp: attachCid})))
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), want) {
			t.Errorf("%d %s, want %s", w.Code, w.Body, want)
		}
	}
	sees(`{"usage":{},"usageAvailable":true,"reserved":{},"reservedAvailable":true}`)
	rowID, id, code, body := r.make("a", cpu1+`,{"name":"gpu","flavorId":"g1","autoscale":true,"min":1,"max":3,"rootVolumeGiB":60}`)
	r.ok("up to three", code, body)
	mustInsert(t, r.db, "cloudResource", pgdoc.M{"_id": "w1", "serviceId": "pve", "projectId": "p1", "type": cloud.TypeServer, "externalId": "100",
		"data": pgdoc.M{"server": pgdoc.M{"name": id + "-gpu-pve1-x-y", "flavor": pgdoc.M{"vcpus": 4, "ram": 8192, "extra_specs": pgdoc.M{"pci_passthrough:alias": "nvidia-3090:1"}}}}})
	sees(`{"usage":{"nvidia-3090":1},"usageAvailable":true,"reserved":{"nvidia-3090":2},"reservedAvailable":true}`)
	code, body = r.edit(rowID, cpu1+`,{"name":"gpu","flavorId":"g1","autoscale":true,"min":1,"max":3,"rootVolumeGiB":60},`+gpuGroup("more", "g1", 1))
	r.refused("one more", code, body, "GPU quota exceeded for nvidia-3090: 3 in use, 1 requested, limit 3")
	r.kube.mu.Lock()
	r.kube.listErr = errors.New("the management cluster is away")
	r.kube.mu.Unlock()
	sees(`{"usage":{"nvidia-3090":1},"usageAvailable":true,"reserved":{},"reservedAvailable":false}`)
}

// The nodes of a GPU group stay on their Proxmox nodes in an upgrade, so the new image has to be on each of them; a plain
// group's may move.
func TestGPUNodeGroupUpgradeNeedsTheImageOnEveryNode(t *testing.T) {
	r := newGPURig(t, nil)
	r.sees("")
	rowID, id, code, body := r.make("a", cpu1+","+gpuGroup("gpu", "g1", 4))
	r.ok("create", code, body)
	before := r.values(id)
	for what, tc := range map[string]struct {
		templates map[string]string
		text      string
	}{
		"nowhere": {nil, "for Kubernetes 1.36.3 is not ready"},
		"on one":  {map[string]string{"pve1=9600": "1.36.3"}, `Node group \"gpu\": the node image with the NVIDIA driver for Kubernetes 1.36.3 is not on the Proxmox node pve2`},
	} {
		r.templates = map[string]string{"pve1=9500": "1.35.10", "pve2=9501": "1.35.10"}
		maps.Copy(r.templates, tc.templates)
		r.sees("")
		code, body = r.upgrade(rowID, "1.36.3")
		r.refused("the image "+what, code, body, tc.text)
		if !reflect.DeepEqual(r.values(id), before) {
			t.Errorf("%s: a refused upgrade changed the cluster", what)
		}
	}
	r.templates["pve1=9600"], r.templates["pve2=9601"] = "1.36.3", "1.36.3"
	r.sees("")
	code, body = r.upgrade(rowID, "1.36.3")
	r.ok("the image on both", code, body)
	if p := r.group(id, "gpu")["machinePlacement"]; !reflect.DeepEqual(p, before["nodeGroups"].([]any)[1].(map[string]any)["machinePlacement"]) {
		t.Errorf("the upgrade moved nodes: %v", p)
	}
	// A cluster without GPU groups does not wait for the image.
	r.templates = map[string]string{"pve1=9500": "1.35.10"}
	r.sees("")
	rowID, _, code, body = r.make("b", cpu1)
	r.ok("a cluster without GPUs", code, body)
	code, body = r.upgrade(rowID, "1.36.3")
	r.ok("its upgrade", code, body)
}

// secondSite gives the project another Proxmox, pve-b, with cards for servers.
func (r *gpuRig) secondSite() {
	r.t.Helper()
	mustInsert(r.t, r.db, "externalService", pgdoc.M{"_id": "pve-b", "name": "pve-b", "type": "CLOUD", "status": "PUBLIC", "config": pgdoc.M{
		"provider": "proxmox", "regions": pgdoc.M{"r2": pgdoc.M{}}, "gpus": pgdoc.M{"gpu1": pgdoc.M{"alias": "nvidia-3090"}},
		"storageProfiles": pgdoc.M{"fast": pgdoc.M{"storages": pgdoc.M{"*": "nvme-u2"}}}, "defaultStorageProfile": "fast",
		"network": pgdoc.M{"zones": pgdoc.M{"pc": pgdoc.M{}}}}})
	r.set("externalService", "k8s", pgdoc.M{"config.cluster.proxmoxServiceId": "pve"})
	r.set("project", "p1", pgdoc.M{"services": []any{
		pgdoc.M{"serviceId": "pve", "provider": "proxmox", "region": "r1", "pool": "pc-p1"},
		pgdoc.M{"serviceId": "k8s", "provider": "kamaji", "region": "r1"}, pgdoc.M{"serviceId": "pve-b", "provider": "proxmox", "region": "r2", "pool": "pc-p1"}}})
	mustInsert(r.t, r.db, "cloudResource", pgdoc.M{"_id": "img-b", "serviceId": "pve-b", "projectId": "p1", "type": cloud.TypeImage, "externalId": "9000",
		"data": pgdoc.M{"image": pgdoc.M{"name": "img", "node": "pve1", "size": 0}}})
	mustInsert(r.t, r.db, "cloudResource", pgdoc.M{"_id": "net-b", "serviceId": "pve-b", "projectId": "p1", "type": cloud.TypeNetwork, "externalId": "v1",
		"data": pgdoc.M{"network": pgdoc.M{"vnet": "v1", "zone": "pc"}}})
}

// serverB asks for a server with a GPU at pve-b. It is never made: the fake can clone nothing.
func (r *gpuRig) serverB() string {
	r.t.Helper()
	_, body := r.callOn("pve-b", http.MethodPost, "/project/p1/cloud", `{"type":"SERVER","data":{"name":"web","flavorId":"g1","imageId":"9000","networkIds":["v1"]}}`)
	return body
}

// GPUs are counted over all locations of a project, by the provider's default limit too, and a node group at the most it may
// have: its nodes, those that are not made yet, and what an autoscaler may add.
func TestGPUQuotaOverLocationsAndNodeGroups(t *testing.T) {
	const over = "GPU quota exceeded for nvidia-3090: "
	r := newGPURig(t, nil)
	r.secondSite()
	r.sees("")
	for _, id := range []string{"pve", "pve-b"} {
		r.set("externalService", id, pgdoc.M{"config.provisioning": pgdoc.M{"quota": pgdoc.M{"gpu": pgdoc.M{"nvidia-3090": 2}}}})
	}
	if body := r.serverB(); strings.Contains(body, over) {
		t.Fatalf("a server with nothing in use: %s", body)
	}
	_, _, code, body := r.make("three", cpu1+`,{"name":"gpu","flavorId":"g1","autoscale":true,"min":1,"max":3,"rootVolumeGiB":60}`)
	r.refused("up to three", code, body, over+"0 in use, 3 requested, limit 2")
	during := ""
	r.kube.before = func() { during = r.serverB() }
	rowID, id, code, body := r.make("two", cpu1+`,{"name":"gpu","flavorId":"g1","autoscale":true,"min":1,"max":2,"rootVolumeGiB":60}`)
	r.ok("up to two", code, body)
	if !strings.Contains(during, over+"2 in use, 1 requested, limit 2") {
		t.Errorf("a server at the other location while the cluster is being written: %s", during)
	}
	if body := r.serverB(); !strings.Contains(body, over+"2 in use, 1 requested, limit 2") {
		t.Errorf("a server at the other location: %s", body)
	}
	if code, body := r.callOn("pve", http.MethodGet, "/project/p1/quota-usage", ""); code != http.StatusOK || !strings.Contains(body, `"reserved":{"nvidia-3090":2}`) {
		t.Errorf("quota usage: %d %s", code, body)
	}
	_, _, code, body = r.make("sibling", cpu1+","+gpu1)
	r.refused("a sibling", code, body, over+"2 in use, 1 requested, limit 2")

	// A node with a row is one of the two, not a third.
	mustInsert(t, r.db, "cloudResource", pgdoc.M{"_id": "w1", "serviceId": "pve", "projectId": "p1", "type": cloud.TypeServer, "externalId": "100",
		"data": pgdoc.M{"server": pgdoc.M{"name": id + "-gpu-pve1-x-y", "flavor": pgdoc.M{"vcpus": 4, "ram": 8192, "extra_specs": pgdoc.M{"pci_passthrough:alias": "nvidia-3090:1"}}}}})
	if body := r.serverB(); !strings.Contains(body, over+"2 in use, 1 requested, limit 2") {
		t.Errorf("a server beside a node with a row: %s", body)
	}
	code, body = r.edit(rowID, cpu2+`,{"name":"gpu","flavorId":"g1","autoscale":true,"min":1,"max":2,"rootVolumeGiB":60}`)
	r.ok("an edit at the limit", code, body)
	code, body = r.edit(rowID, cpu2+`,{"name":"gpu","flavorId":"g1","autoscale":true,"min":1,"max":3,"rootVolumeGiB":60}`)
	r.refused("one more", code, body, over+"2 in use, 1 requested, limit 2")

	// What cannot be read is no zero.
	r.kube.mu.Lock()
	r.kube.listErr = errors.New("the management cluster is away")
	r.kube.mu.Unlock()
	if body := r.serverB(); !strings.Contains(body, "Quota usage is temporarily unavailable") {
		t.Errorf("a server while the node groups cannot be read: %s", body)
	}
	r.kube.mu.Lock()
	r.kube.listErr = nil
	r.kube.mu.Unlock()
	code, body = r.edit(rowID, cpu2)
	r.ok("the GPU group removed", code, body)
	if body := r.serverB(); strings.Contains(body, over) {
		t.Errorf("a server beside the one node that is still there: %s", body)
	}

	// The other order: servers being built at the other location, held by a reservation alone.
	if _, err := r.db.C("cloudResource").DeleteByID(context.Background(), "w1"); err != nil {
		t.Fatal(err)
	}
	building := pgdoc.M{"_id": "b", "serviceId": "pve-b", "projectId": "p1", "servers": 1, "gpuModel": "nvidia-3090", "gpuCount": 2,
		"createdAt": "2026-12-26T00:00:00Z", "expiresAt": "2999-01-01T00:00:00Z"}
	mustInsert(t, r.db, "pveQuotaReservation", building)
	code, body = r.edit(rowID, cpu2+","+gpu1)
	r.refused("a node group beside a server that is built elsewhere", code, body, over+"2 in use, 1 requested, limit 2")
	if _, err := r.db.C("pveQuotaReservation").DeleteByID(context.Background(), "b"); err != nil {
		t.Fatal(err)
	}
	// Each looks only once the check before it has written what it gave: here one that holds the project's lock.
	for what, ask := range map[string]func() string{"a server": r.serverB, "a node group": func() string { _, body := r.edit(rowID, cpu2+","+gpu1); return body }} {
		release, held, err := lock.New(r.db).Hold(context.Background(), "gpu-quota:p1", time.Minute, 0)
		if err != nil || !held {
			t.Fatal(held, err)
		}
		answer := make(chan string, 1)
		go func() { answer <- ask() }()
		time.Sleep(500 * time.Millisecond)
		mustInsert(t, r.db, "pveQuotaReservation", building)
		release()
		if body := <-answer; !strings.Contains(body, over+"2 in use, 1 requested, limit 2") {
			t.Errorf("%s beside a check that ends later: %s", what, body)
		}
		if _, err := r.db.C("pveQuotaReservation").DeleteByID(context.Background(), "b"); err != nil {
			t.Fatal(err)
		}
	}
	r.quota(pgdoc.M{"servers": 50, "gpu": pgdoc.M{"nvidia-3090": 2}}) // two holds, of the servers and of the GPUs
	code, body = r.edit(rowID, cpu2+","+gpu1)
	r.ok("once it is gone", code, body)
	if n, err := r.db.C("pveQuotaReservation").Count(context.Background(), pgdoc.M{}); err != nil || n != 0 {
		t.Errorf("%d holds left (%v)", n, err)
	}
}

// Requests sent together: the last card goes to one of two clusters, and with cards for both the last of the quota does.
func TestGPUNodeGroupsRace(t *testing.T) {
	r := newGPURig(t, nil)
	r.secondProvider()
	r.set("externalService", "k8s2", pgdoc.M{"config.argocd.chartVersion": kamaji.GPUChartVersion, "config.cluster.gpuNodeGroups": true})
	r.sees("")
	for _, tc := range []struct {
		name, text string
		cards      []string
		quota      pgdoc.M
	}{
		{"one card", "can get their GPUs", []string{"pve1 16"}, pgdoc.M{}},
		{"quota for one", "GPU quota exceeded", []string{"pve1 16", "pve1 17", "pve2 16"}, pgdoc.M{"gpu": pgdoc.M{"*": 1}}},
	} {
		r.cards["k8s-nvidia-3090"] = tc.cards
		r.quota(tc.quota)
		for round := range 6 {
			r.resetClusters(t)
			var wg sync.WaitGroup
			var mu sync.Mutex
			made, refused := 0, 0
			for _, provider := range []string{"k8s", "k8s2"} {
				wg.Go(func() {
					code, body := r.makeOn(provider, "c", gpu1)
					mu.Lock()
					defer mu.Unlock()
					switch {
					case code == http.StatusOK:
						made++
					case code == http.StatusConflict && strings.Contains(body, tc.text):
						refused++
					default:
						t.Errorf("%s: %d %s", tc.name, code, body)
					}
				})
			}
			wg.Wait()
			if made != 1 || refused != 1 {
				t.Fatalf("%s, round %d: %d made, %d refused", tc.name, round, made, refused)
			}
		}
	}
}
