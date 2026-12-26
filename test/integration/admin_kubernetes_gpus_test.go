//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/admin"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/pricing"
	"github.com/mutex-solutions/proxcloud/internal/platform/pveflavor"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

// Each thing that GPUs for Kubernetes nodes need is one row of Test connection, and its lack shows on that row alone. The site is
// one where a customer could make such a node group: a release with the provider build pc.5, two Proxmox nodes with a card each.
func TestKubernetesGPUChecks(t *testing.T) {
	ctx := context.Background()
	db := freshPG(t)
	enc := textcrypt.New("test-key")
	esSvc := externalservice.NewService(externalservice.NewRepo(db), enc)
	h := admin.NewHandler(admin.NewRepo(db), nil, nil, nil, pricing.NewRepo(db), nil, nil, nil, audit.NewService(audit.NewRepo(db), slog.Default()), esSvc, "r1", attachIss, attachCid)
	flavors := pveflavor.New(db)
	h.SetPVEFlavors(flavors)

	const card = "id=10de:2204,iommugroup=16,node=%s,path=0000:16:00.0,description=proxcloud socket=0 at=pci0000:00/0000:16:00.0 peers=none"
	template := func(vmid int, node, version, os string) map[string]any {
		return map[string]any{"type": "qemu", "template": 1, "vmid": vmid, "node": node, "pool": "pc-templates", "name": fmt.Sprint("t", vmid),
			"tags": "pc-k8s;pc-k8s-" + strings.ReplaceAll(version, ".", "-") + ";pc-k8s-os-" + os + ";pc-v-202612250000"}
	}
	var answers map[string]any   // path → data; a number is a status
	var rights map[string]string // the privileges of the portal token on a path, when they are others than below
	site := func() {
		rights = map[string]string{"/mapping/pci/k8s-3090": "Mapping.Audit Mapping.Use Permissions.Modify"}
		answers = map[string]any{
			"/version":                     map[string]any{"version": "9.2.1"},
			"/cluster/firewall/options":    map[string]any{"enable": 1},
			"/nodes":                       []any{map[string]any{"node": "pve1", "status": "online"}, map[string]any{"node": "pve2", "status": "online"}},
			"/cluster/mapping/pci":         []any{map[string]any{"id": "k8s-3090", "checks": []any{}, "map": []any{fmt.Sprintf(card, "pve1"), fmt.Sprintf(card, "pve2")}}},
			"/cluster/resources":           []any{template(9500, "pve1", "1.36.3", "ubuntu-2604-nvidia"), template(9501, "pve2", "1.36.3", "ubuntu-2604-nvidia"), template(9200, "pve1", "1.36.3", "ubuntu-2604")},
			"/nodes/pve1/firewall/options": map[string]any{"nftables": 1}, "/nodes/pve2/firewall/options": map[string]any{"nftables": 1},
			"/access/acl":              []any{map[string]any{"path": "/mapping/pci/k8s-3090", "type": "user", "ugid": "capmox@pve", "roleid": "PVEMappingUser", "propagate": 0}},
			"/nodes/pve1/hardware/pci": []any{map[string]any{"id": "0000:16:00.0", "device_name": "GA102 [GeForce RTX 3090]"}},
			"/nodes/pve2/hardware/pci": []any{map[string]any{"id": "0000:16:00.0", "device_name": "GA102 [GeForce RTX 3090]"}},
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/api2/json")
		data, ok := answers[path]
		if path == "/access/permissions" {
			at := r.URL.Query().Get("path")
			privs, other := rights[at]
			if !other {
				privs = strings.Join(pve.PlatformRolePrivileges(), " ")
			}
			have := map[string]any{}
			for _, p := range strings.Fields(privs) {
				have[p] = 1
			}
			data, ok = map[string]any{at: have}, true
		}
		if status, is := data.(int); is {
			w.WriteHeader(status)
			return
		}
		if !ok {
			w.WriteHeader(http.StatusNotImplemented)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
	}))
	t.Cleanup(srv.Close)
	h.SetProxmox(func(es *externalservice.ExternalService) (*pve.Service, error) {
		return pve.NewService(es.PVEConfig(), es.ID, "pc-")
	})
	router := chi.NewRouter()
	h.Routes(router)

	set := func(coll, id string, fields pgdoc.M) {
		t.Helper()
		if _, err := db.C(coll).SetByID(ctx, id, fields, nil); err != nil {
			t.Fatal(err)
		}
	}
	mustInsert(t, db, "externalService", pgdoc.M{"_id": "pve", "name": "Proxmox", "type": externalservice.TypeCloud, "status": externalservice.StatusPublic,
		"config": pgdoc.M{"provider": "proxmox", "region": "r1", "apiUrl": srv.URL, "tokenId": pve.DefaultPlatformTokenID}, "secret": pgdoc.M{"tokenSecret": enc.Encrypt("s")}})
	mustInsert(t, db, "externalService", pgdoc.M{"_id": "k8s", "name": "Clusters", "type": externalservice.TypeCloud, "status": externalservice.StatusPublic, "config": pgdoc.M{"provider": "kamaji"}})
	mustInsert(t, db, "externalService", pgdoc.M{"_id": "k8s-b", "name": "Elsewhere", "type": externalservice.TypeCloud, "status": externalservice.StatusPublic, "config": pgdoc.M{"provider": "kamaji", "cluster": pgdoc.M{"proxmoxServiceId": "pve-b"}}})
	mustInsert(t, db, "pricePlan", pgdoc.M{"_id": "plan", "name": "p", "enabled": true, "accessMode": "PUBLIC"})
	mustInsert(t, db, "pricePlanRule", pgdoc.M{"_id": "cpu", "name": "cpu", "pricePlanId": "plan", "timeUnit": "hour", "resourceType": "instance",
		"prices": []any{pgdoc.M{"attributeName": "vcpus", "tiers": []any{pgdoc.M{"value": "1"}}}}})
	mustInsert(t, db, "pricePlanRule", pgdoc.M{"_id": "gpu", "name": "gpu", "pricePlanId": "plan", "timeUnit": "hour", "resourceType": "instance",
		"prices": []any{pgdoc.M{"attributeName": "gpu_count", "tiers": []any{pgdoc.M{"value": "1"}}}}})
	mustInsert(t, db, platformlife.InstallationCollection, pgdoc.M{"_id": "pi-1", "status": pgdoc.M{"bom": pgdoc.M{"sha256": "an older one"}}})
	k8s := func(cluster pgdoc.M, more pgdoc.M) {
		block := pgdoc.M{"proxmoxServiceId": "pve", "gpuNodeGroups": true, "versions": pgdoc.M{"1.36.3": "pve1=9200"}}
		for k, v := range cluster {
			block[k] = v
		}
		fields := pgdoc.M{"config.cluster": block, "config.argocd": pgdoc.M{"chartVersion": kamaji.GPUChartVersion}, "config.platformInstallationId": nil, "config.notOffered": nil, "status": externalservice.StatusPublic}
		for k, v := range more {
			fields[k] = v
		}
		set("externalService", "k8s", fields)
	}
	gpus := func(m pgdoc.M, geForce any) {
		set("externalService", "pve", pgdoc.M{"config.gpus": m, "config.nvidiaDriver": pgdoc.M{"geforce": geForce}})
	}
	marked := pgdoc.M{"k8s-3090": pgdoc.M{"alias": "nvidia-3090", "kubernetes": true}, "gpu-1": pgdoc.M{"alias": "nvidia-4090"}}
	saved := platformlife.Current
	t.Cleanup(func() { platformlife.Current = saved })
	cur, err := saved()
	if err != nil {
		t.Fatal(err)
	}
	pins := func(image string) {
		b := *cur.BOM
		b.Images.CAPMOX = image
		platformlife.Current = func() (platformlife.Embedded, error) { return platformlife.Embedded{SHA256: cur.SHA256, BOM: &b}, nil }
	}
	flavor := func(active bool) {
		if err := flavors.Save(ctx, &pveflavor.Flavor{Slug: "g1", GPUModel: "NVIDIA_3090", GPUCount: 1, VCPUs: 4, RAMMb: 8192, DiskGb: 30, Active: active}); err != nil {
			t.Fatal(err)
		}
	}
	rule := func(model string, more ...any) {
		set("pricePlanRule", "gpu", pgdoc.M{"filters": append([]any{pgdoc.M{"attributeName": "gpu_model", "operator": "eq", "value": model}}, more...)})
	}
	only := func(attribute, value string) pgdoc.M {
		return pgdoc.M{"attributeName": attribute, "operator": "eq", "value": value}
	}
	closed := pgdoc.M{"config.notOffered": []any{"kubernetes-gpu"}}
	right := func() {
		site()
		k8s(nil, nil)
		gpus(marked, true)
		pins("example.org/capmox:v0.9.2-pc.5@sha256:1")
		flavor(true)
		rule("nvidia-3090")
	}
	body := `{}`
	check := func(query string) (rows map[string]string, order []string, warnings string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/admin/service/proxmox/auth?externalServiceId=pve"+query, strings.NewReader(body))
		req = req.WithContext(httpx.WithRC(req.Context(), &httpx.RequestContext{Sub: "op-sub", Issuer: attachIss, Azp: attachCid}))
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		var out struct{ Data admin.PVEAuthResponse }
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != http.StatusOK {
			t.Fatalf("test connection: %d %s", w.Code, w.Body)
		}
		rows = map[string]string{}
		for _, c := range out.Data.Checks {
			if id, is := strings.CutPrefix(c.ID, "kubernetes-gpu:"); is {
				rows[id] = c.Status + " " + c.Message
				order = append(order, id)
			}
		}
		return rows, order, strings.Join(out.Data.Warnings, "\n")
	}

	right()
	rows, order, warnings := check("&checks=all")
	if got := strings.Join(order, " "); got != "provider cards rights image geforce price" {
		t.Fatalf("rows: %s", got)
	}
	for id, row := range rows {
		if !strings.HasPrefix(row, "ok ") {
			t.Errorf("a site that has everything, %s: %s", id, row)
		}
	}
	if !strings.Contains(rows["provider"], "Clusters") || strings.Contains(rows["provider"], "Elsewhere") || !strings.Contains(rows["cards"], "pve1, pve2") || warnings == "" || strings.Contains(warnings, "Kubernetes nodes") {
		t.Errorf("rows %v, warnings %s", rows, warnings)
	}

	old := strings.Replace(fmt.Sprintf(card, "pve1"), "10de:2204", "10de:1b38", 1)
	for _, tc := range []struct {
		name, row, text string
		wrong           func()
	}{
		{"this release has an old build", "provider", "warn Clusters: this release brings a build of the Cluster API provider for Proxmox that ignores GPUs", func() { pins("example.org/capmox:v0.9.2-pc.4@sha256:1") }},
		{"the build is not published", "provider", "warn Clusters: this release brings a build", func() { pins("example.org/capmox:v0.9.2-pc.5@pending") }},
		{"the platform has not been upgraded", "provider", "warn Clusters: the platform runs a build of the Cluster API provider for Proxmox that ignores GPUs. Upgrade it on the Managed services page",
			func() { k8s(nil, pgdoc.M{"config.platformInstallationId": "pi-1"}) }},
		{"the switch is off", "provider", "config.cluster.gpuNodeGroups is not true", func() { k8s(pgdoc.M{"gpuNodeGroups": false}, nil) }},
		{"the platform has the build and not the key", "provider", "config.cluster.gpuNodeGroups is not true. The next run of the platform writes it", func() {
			set(platformlife.InstallationCollection, "pi-1", pgdoc.M{"status": pgdoc.M{"bom": pgdoc.M{"sha256": cur.SHA256}}})
			k8s(pgdoc.M{"gpuNodeGroups": false}, pgdoc.M{"config.platformInstallationId": "pi-1"})
		}},
		{"an old chart", "provider", "new clusters get the cluster chart 0.3.2, and GPUs need 0.3.3", func() { k8s(nil, pgdoc.M{"config.argocd": pgdoc.M{"chartVersion": "0.3.2"}}) }},
		{"shared workers", "provider", "its clusters share their worker network", func() { k8s(pgdoc.M{"sharedWorkers": pgdoc.M{"pool": "w", "bridge": "v1"}}, nil) }},
		{"no provider", "provider", "warn No Kubernetes provider that is turned on puts the nodes of its clusters on this Proxmox", func() { k8s(nil, pgdoc.M{"status": externalservice.StatusDisabled}) }},
		{"closed by the operator", "provider", "ok Closed by you (kubernetes-gpu in config.notOffered): Clusters.", func() { k8s(nil, closed) }},
		{"closed, with the switch off", "provider", "Clusters (closed by you): config.cluster.gpuNodeGroups is not true", func() { k8s(pgdoc.M{"gpuNodeGroups": false}, closed) }},

		{"no such mapping", "cards", "Mapping k8s-3090: Proxmox does not have it, or does not show it to the token.", func() { answers["/cluster/mapping/pci"] = []any{} }},
		{"an entry that was not scanned", "cards", "Node pve2, mapping k8s-3090: 0000:16:00.0: Not scanned", func() {
			answers["/cluster/mapping/pci"] = []any{map[string]any{"id": "k8s-3090", "checks": []any{}, "map": []any{fmt.Sprintf(card, "pve1"), "id=10de:2204,iommugroup=16,node=pve2,path=0000:16:00.0"}}}
		}},
		{"a card older than Turing", "cards", "Node pve1, mapping k8s-3090: 0000:16:00.0: The driver image does not support this card", func() {
			answers["/cluster/mapping/pci"] = []any{map[string]any{"id": "k8s-3090", "checks": []any{}, "map": []any{old, fmt.Sprintf(card, "pve2")}}}
		}},
		{"another maker's name", "cards", "Mapping k8s-3090: its alias rtx-3090 does not begin with nvidia-", func() {
			gpus(pgdoc.M{"k8s-3090": pgdoc.M{"alias": "rtx-3090", "kubernetes": true}}, true)
			if err := flavors.Save(ctx, &pveflavor.Flavor{Slug: "g1", GPUModel: "rtx-3090", GPUCount: 1, VCPUs: 4, RAMMb: 8192, DiskGb: 30, Active: true}); err != nil {
				t.Fatal(err)
			}
			rule("rtx-3090")
		}},
		{"a mark that is a word", "cards", "Mapping k8s-4090: its kubernetes value in config.gpus is neither true nor false", func() {
			gpus(pgdoc.M{"k8s-3090": marked["k8s-3090"], "k8s-4090": pgdoc.M{"alias": "nvidia-4090", "kubernetes": "true"}}, true)
		}},

		{"a mapping without its model", "cards", "Mapping k8s-4090: it has no alias in config.gpus, so nobody gets its cards", func() {
			gpus(pgdoc.M{"k8s-3090": marked["k8s-3090"], "k8s-4090": pgdoc.M{"kubernetes": true}}, true)
		}},

		{"the portal lacks its row", "rights", "The portal token lacks Permissions.Modify on /mapping/pci/k8s-3090\nRun the managed-services script again", func() { rights["/mapping/pci/k8s-3090"] = "Mapping.Audit Mapping.Use" }},
		{"capmox@pve lacks its row", "rights", "capmox@pve has no PVEMappingUser on /mapping/pci/k8s-3090", func() { answers["/access/acl"] = []any{} }},

		{"no image for a version", "image", "Clusters: no node image with the NVIDIA driver for Kubernetes 1.37.4. Add NVIDIA driver on the Template updates page makes it. It is a published template in the pool pc-templates with the tags pc-k8s, pc-k8s-1-37-4 and pc-k8s-os-ubuntu-2604-nvidia.",
			func() { k8s(pgdoc.M{"versions": pgdoc.M{"1.36.3": "pve1=9200", "1.37.4": "pve1=9300"}}, nil) }},
		{"no version on offer", "image", "Clusters: it offers no Kubernetes version (config.cluster.versions)", func() { k8s(pgdoc.M{"versions": pgdoc.M{}}, nil) }},
		{"no image on a node with a card", "image", "for Kubernetes 1.36.3 is not on pve2, so the cards there are not used",
			func() { answers["/cluster/resources"] = []any{template(9500, "pve1", "1.36.3", "ubuntu-2604-nvidia")} }},
		{"closed, and no image at all", "image", "Clusters (closed by you): no node image with the NVIDIA driver for Kubernetes 1.36.3", func() { k8s(nil, closed); answers["/cluster/resources"] = []any{} }},
		{"a pin on the plain image", "image", `config.cluster.imageVariants.nvidia names "pve1=9200" for 1.36.3`,
			func() { k8s(pgdoc.M{"imageVariants": pgdoc.M{"nvidia": pgdoc.M{"1.36.3": "pve1=9200"}}}, nil) }},

		{"GeForce cards that nobody turned on", "geforce", "These are GeForce cards by their names, or have none: pve1 0000:16:00.0 (k8s-3090), pve2 0000:16:00.0 (k8s-3090)", func() { gpus(marked, nil) }},

		{"no flavor", "price", "No active flavor has a GPU of the model nvidia-3090", func() { flavor(false) }},
		{"no price rule for the GPU", "price", "Flavor g1: no price rule of an enabled public plan bills its GPUs (no gpu rule)", func() { rule("nvidia-4090") }},
		{"a price rule for another region", "price", "Flavor g1: no price rule", func() { rule("nvidia-3090", only("region", "r2")) }},
		{"a price rule for another provider", "price", "Flavor g1: no price rule", func() { rule("nvidia-3090", only("service_id", "pve-b")) }},
		{"a price rule for this site alone", "price", "ok A flavor has these GPUs, and a price rule bills them.", func() { rule("nvidia-3090", only("region", "r1"), only("service_id", "pve")) }},
		{"flavors without GPUs alone", "price", "Clusters: the flavors that it allows (config.cluster.flavors) have no GPU of the model nvidia-3090. Add one of g1.", func() { k8s(pgdoc.M{"flavors": []any{"s2-medium"}}, nil) }},
		{"closed, with flavors without GPUs alone", "price", "Clusters (closed by you): the flavors that it allows", func() { k8s(pgdoc.M{"flavors": []any{"s2-medium"}}, closed) }},
		{"a list of flavors with it", "price", "ok A flavor has these GPUs", func() { k8s(pgdoc.M{"flavors": []any{"s2-medium", "g1"}}, nil) }},
	} {
		right()
		tc.wrong()
		rows, _, _ := check("&checks=all")
		if !strings.Contains(rows[tc.row], tc.text) || !strings.HasPrefix(tc.text, "ok ") && !strings.HasPrefix(rows[tc.row], "warn ") {
			t.Errorf("%s: %s, want %q", tc.name, rows[tc.row], tc.text)
		}
		for id, row := range rows {
			if id != tc.row && !strings.HasPrefix(row, "ok ") {
				t.Errorf("%s: %s warns too: %s", tc.name, id, row)
			}
		}
	}

	// A row does not speak well of what nobody looked at: what it would have looked at is missing, and another row says why.
	const pass = "Every Kubernetes version on offer has a node image with the NVIDIA driver"
	right()
	k8s(nil, pgdoc.M{"status": externalservice.StatusDisabled})
	answers["/cluster/resources"] = []any{}
	if rows, _, _ := check("&checks=all"); !strings.HasPrefix(rows["image"], "ok No node image was looked for: ") {
		t.Errorf("no provider and no image: %s", rows["image"])
	}
	right()
	answers["/cluster/mapping/pci"] = []any{}
	answers["/cluster/resources"] = []any{template(9500, "pve1", "1.36.3", "ubuntu-2604-nvidia")}
	if rows, _, _ := check("&checks=all"); !strings.HasPrefix(rows["image"], "ok "+pass+". Whether it is on the Proxmox nodes with cards was not looked at") {
		t.Errorf("no card, and an image on one node: %s", rows["image"])
	}
	right() // the card of pve2 is not sound, and the image is missing there too
	answers["/cluster/mapping/pci"] = []any{map[string]any{"id": "k8s-3090", "checks": []any{}, "map": []any{fmt.Sprintf(card, "pve1"), "id=10de:2204,iommugroup=16,node=pve2,path=0000:16:00.0"}}}
	answers["/cluster/resources"] = []any{template(9500, "pve1", "1.36.3", "ubuntu-2604-nvidia")}
	if rows, _, _ := check("&checks=all"); !strings.Contains(rows["image"], "is not on pve2") {
		t.Errorf("no image where a card is not sound: %s", rows["image"])
	}
	right() // which build a provider has cannot be read, and there are two of them
	k8s(pgdoc.M{"versions": pgdoc.M{"1.37.4": "pve1=9300"}}, nil)
	set("externalService", "k8s-b", pgdoc.M{"config.cluster": pgdoc.M{"proxmoxServiceId": "pve", "gpuNodeGroups": true, "versions": pgdoc.M{"1.37.4": "pve1=9300"}}})
	platformlife.Current = func() (platformlife.Embedded, error) { return platformlife.Embedded{}, errors.New("no BOM") }
	rows, _, _ = check("&checks=all")
	for _, name := range []string{"Clusters", "Elsewhere"} {
		if !strings.Contains(rows["provider"], name+": which build of the Cluster API provider for Proxmox it has could not be checked: no BOM") || !strings.Contains(rows["image"], name+": no node image") {
			t.Errorf("a build that cannot be read, %s: %v", name, rows)
		}
	}
	set("externalService", "k8s-b", pgdoc.M{"config.cluster": pgdoc.M{"proxmoxServiceId": "pve-b"}})
	right()
	h.SetPVEFlavors(nil)
	if rows, _, _ := check("&checks=all"); !strings.HasPrefix(rows["price"], "warn This could not be checked") {
		t.Errorf("an API without flavors: %s", rows["price"])
	}
	h.SetPVEFlavors(flavors)

	// With the switch off, other cards are fine, and a node that does not answer is named: on the cards as well.
	right()
	gpus(marked, false)
	answers["/nodes/pve1/hardware/pci"] = []any{map[string]any{"id": "0000:16:00.0", "device_name": "GA102GL [RTX A6000]"}}
	answers["/nodes/pve2/hardware/pci"] = 595
	if rows, _, _ := check("&checks=all"); rows["geforce"] != "warn Whether the cards of pve2 are GeForce cards is not known: no answer." {
		t.Errorf("a silent node: %s", rows["geforce"])
	}
	// What cannot be read is said on its row, and the others are there.
	right()
	answers["/access/acl"] = 500
	if rows, _, _ := check("&checks=all"); !strings.Contains(rows["rights"], "This could not be checked: ") || !strings.HasPrefix(rows["image"], "ok ") || len(rows) != 6 {
		t.Errorf("a read that fails: %v", rows)
	}

	// A connection that is tried before it is saved: every row speaks of the Proxmox that was asked, not of the stored one.
	right()
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data := map[string]any{"/version": map[string]any{"version": "9.2.1"}, "/cluster/mapping/pci": []any{}, "/cluster/resources": []any{}, "/access/acl": []any{}, "/access/permissions": map[string]any{}}
		d, ok := data[strings.TrimPrefix(r.URL.Path, "/api2/json")]
		if !ok {
			w.WriteHeader(http.StatusNotImplemented)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": d})
	}))
	t.Cleanup(other.Close)
	body = fmt.Sprintf(`{"apiUrl":%q,"tokenId":%q,"tokenSecret":"s"}`, other.URL, pve.DefaultPlatformTokenID)
	if rows, _, _ := check("&checks=all"); !strings.Contains(rows["cards"], "Mapping k8s-3090: Proxmox does not have it") || !strings.Contains(rows["rights"], "The portal token lacks") || !strings.Contains(rows["image"], "no node image with the NVIDIA driver") {
		t.Errorf("another Proxmox: %v", rows)
	}
	body = `{}`

	// Only the full list has the rows, and only for a site that has set cards apart.
	right()
	answers["/access/acl"] = []any{}
	if rows, _, warnings := check(""); len(rows) != 0 || strings.Contains(warnings, "PVEMappingUser") {
		t.Errorf("the default call: %v, %s", rows, warnings)
	}
	gpus(pgdoc.M{"gpu-1": pgdoc.M{"alias": "nvidia-4090"}}, nil)
	if rows, _, _ := check("&checks=all"); len(rows) != 0 {
		t.Errorf("a site without cards for Kubernetes nodes: %v", rows)
	}
	gpus(pgdoc.M{"gpu-1": pgdoc.M{"alias": "nvidia-4090"}, "k8s-3090": pgdoc.M{"alias": " ", "kubernetes": true}}, nil)
	if rows, _, _ := check("&checks=all"); len(rows) != 1 || !strings.Contains(rows["cards"], "warn Mapping k8s-3090: it has no alias") {
		t.Errorf("a site whose only mark has no model: %v", rows)
	}
}
