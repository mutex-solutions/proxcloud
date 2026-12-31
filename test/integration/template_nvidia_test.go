//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/platform/admin"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/templateupdates"
	"github.com/mutex-solutions/proxcloud/pkg/textcrypt"
)

const nvidiaPath = "/admin/template-updates/nvidia"

func nvidiaFixture(t *testing.T) *tlFixture {
	t.Helper()
	f := newTLFixture(t, true)
	f.svc.Nvidia = templateupdates.PGNvidia{DB: f.db}
	if err := f.svc.Nvidia.Ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.pv.vms[9210] = &fakeVMRow{node: "pve1", template: true, cfg: map[string]string{"name": "pc-ubuntu-2604-202612010000", "pool": pve.TemplatePool,
		"tags": "proxcloud;pc-public;pc-img-ubuntu-2604;pc-v-202612010000", "scsi0": "local-zfs:base-9210-disk-0,size=6G"}}
	f.pv.vms[9211] = &fakeVMRow{node: "pve1", template: true, cfg: map[string]string{"name": "ubuntu-2604-kube-v1.37.4", "pool": pve.TemplatePool,
		"tags": "proxcloud;pc-k8s;pc-k8s-1-37-4;pc-k8s-os-ubuntu-2604", "scsi0": "local-zfs:base-9211-disk-0,size=8G"}}
	return f
}

type nvidiaView struct {
	NetworkProblem string `json:"networkProblem"`
	Licence        *struct {
		By string    `json:"by"`
		At time.Time `json:"at"`
	} `json:"licence"`
	GeForce struct {
		On    bool     `json:"on"`
		Cards []string `json:"cards"`
	} `json:"geforce"`
	Lines []struct {
		Line  string   `json:"line"`
		Nodes []string `json:"nodes"`
	} `json:"lines"`
	Images []struct {
		ID    string `json:"id"`
		State string `json:"state"`
	} `json:"images"`
}

func (f *tlFixture) nvidia(t *testing.T, sub string) nvidiaView {
	t.Helper()
	w := f.do(sub, "GET", nvidiaPath+"?serviceId=svc-pve", nil)
	if w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	var env struct {
		Data nvidiaView `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatal(err)
	}
	return env.Data
}

// The button's API: nothing starts without the yes to NVIDIA's licence; the yes is kept with who gave it, is in the audit log and is not asked
// again; a save of the provider does not take it away and cannot make it; the GeForce switch is set in the same call.
func TestNvidiaDriverAPI(t *testing.T) {
	f := nvidiaFixture(t)
	ctx := context.Background()
	v := f.nvidia(t, "support-sub")
	if v.Licence != nil || v.NetworkProblem != "" || len(v.GeForce.Cards) != 0 || len(v.Images) != 0 || len(v.Lines) != 2 || v.Lines[0].Line != "ubuntu-2604" || v.Lines[1].Line != "ubuntu-2604-k8s-1.37.4" ||
		!slices.Equal(v.Lines[0].Nodes, []string{"pve1"}) {
		t.Fatalf("%+v", v)
	}
	// The GeForce cards of the provider's mappings, and one without a name, are what the switch is about; a workstation card is not.
	if _, err := f.db.C("externalService").SetByID(ctx, "svc-pve", map[string]any{"config.gpus": map[string]any{
		"gpu-pve1-0100": map[string]any{"alias": "nvidia-3080"}, "gpu-pve1-0200": map[string]any{"alias": "nvidia-a6000"}, "gpu-pve1-0300": map[string]any{"alias": "nvidia-new"}}}, nil); err != nil {
		t.Fatal(err)
	}
	mapping := func(id, addr, device string) map[string]any {
		return map[string]any{"id": id, "map": []string{"node=pve1,path=" + addr + ",id=10de:" + device}}
	}
	f.pv.mu.Lock()
	f.pv.answers = map[string]any{
		"/cluster/mapping/pci": []any{mapping("gpu-pve1-0100", "0000:01:00.0", "2206"), mapping("gpu-pve1-0200", "0000:02:00.0", "2230"), mapping("gpu-pve1-0300", "0000:03:00.0", "2bb1")},
		"/nodes/pve1/hardware/pci": []any{map[string]any{"id": "0000:01:00.0", "device_name": "GA102 [GeForce RTX 3080]"}, map[string]any{"id": "0000:02:00.0", "device_name": "GA102GL [RTX A6000]"},
			map[string]any{"id": "0000:03:00.0"}}}
	f.pv.mu.Unlock()
	if v = f.nvidia(t, "admin-sub"); v.GeForce.On || !slices.Equal(v.GeForce.Cards, []string{"pve1 0000:01:00.0 (gpu-pve1-0100)", "pve1 0000:03:00.0 (gpu-pve1-0300)"}) {
		t.Fatalf("GeForce cards: %+v", v.GeForce)
	}
	both := []string{"ubuntu-2604", "ubuntu-2604-k8s-1.37.4"}
	for name, tt := range map[string]struct {
		sub    string
		body   map[string]any
		status int
		code   string
	}{
		"a reader":           {"support-sub", map[string]any{"serviceId": "svc-pve", "lines": both, "acceptLicence": true}, 403, "permission_missing"},
		"no yes":             {"admin-sub", map[string]any{"serviceId": "svc-pve", "lines": both}, 409, "licence_not_accepted"},
		"a no":               {"admin-sub", map[string]any{"serviceId": "svc-pve", "lines": both, "acceptLicence": false}, 409, "licence_not_accepted"},
		"an image not there": {"admin-sub", map[string]any{"serviceId": "svc-pve", "lines": []string{"debian-13"}, "acceptLicence": true}, 409, "line_missing"},
		"no image":           {"admin-sub", map[string]any{"serviceId": "svc-pve", "acceptLicence": true}, 400, "no_lines"},
		"no provider":        {"admin-sub", map[string]any{"serviceId": "nope", "lines": both, "acceptLicence": true}, 409, "provider_missing"},
	} {
		if w := f.do(tt.sub, "POST", nvidiaPath, tt.body); w.Code != tt.status || errCode(w) != tt.code {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	if v = f.nvidia(t, "admin-sub"); v.Licence != nil || len(v.Images) != 0 {
		t.Fatalf("a refused call kept something: %+v", v)
	}
	w := f.do("admin-sub", "POST", nvidiaPath, map[string]any{"serviceId": "svc-pve", "lines": both, "acceptLicence": true, "geforce": true})
	if w.Code != 200 || strings.Count(w.Body.String(), `"node":"pve1"`) != 2 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if v = f.nvidia(t, "admin-sub"); v.Licence == nil || v.Licence.By != "admin-sub" || !v.GeForce.On || len(v.Images) != 2 || v.Images[0].State != "running" {
		t.Fatalf("%+v", v)
	}

	// Who gave the yes is in the audit log, once.
	yes := func() int { return f.licenceRows(t) }
	for deadline := time.Now().Add(5 * time.Second); yes() == 0 && time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
	}
	if yes() != 1 {
		t.Fatalf("%d audit rows with the yes", yes())
	}
	// A second yes, which comes with a change of the switch, does not replace the first.
	first := v.Licence.At
	for _, on := range []bool{false, true} {
		if w := f.do("admin-sub", "POST", nvidiaPath, map[string]any{"serviceId": "svc-pve", "lines": both, "acceptLicence": true, "geforce": on}); w.Code != 200 {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
		if v = f.nvidia(t, "admin-sub"); v.GeForce.On != on || v.Licence == nil || !v.Licence.At.Equal(first) {
			t.Fatalf("after a second yes: %+v, the first was at %s", v, first)
		}
	}

	// The provider's own page saves its block, which may not know the yes, may name another, or may be null, which its JSON editor
	// takes. A save of something else leaves the switch on.
	for _, tt := range []struct {
		config map[string]any
		on     bool
	}{
		{map[string]any{"gpus": map[string]any{}}, true},
		{map[string]any{"nvidiaDriver": map[string]any{"geforce": false}}, false},
		{map[string]any{"nvidiaDriver": map[string]any{"licence": map[string]any{"by": "someone", "at": "2020-01-01T00:00:00Z"}}}, false},
		{map[string]any{"nvidiaDriver": nil}, false},
	} {
		if w := f.do("admin-sub", "PUT", "/admin/service/svc-pve", map[string]any{"config": tt.config}); w.Code != 200 {
			t.Fatalf("save: %d %s", w.Code, w.Body)
		}
		if v = f.nvidia(t, "admin-sub"); v.Licence == nil || v.Licence.By != "admin-sub" || v.GeForce.On != tt.on {
			t.Fatalf("after the save of %v: %+v", tt.config, v)
		}
	}
	// Not asked again.
	if w := f.do("admin-sub", "POST", nvidiaPath, map[string]any{"serviceId": "svc-pve", "lines": both}); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	// And on another provider it is.
	f.pv2.vms[9210] = &fakeVMRow{node: "pve1", template: true, cfg: map[string]string{"name": "pc-ubuntu-2604-202612010000", "pool": pve.TemplatePool,
		"tags": "proxcloud;pc-public;pc-img-ubuntu-2604;pc-v-202612010000", "scsi0": "local-zfs:base-9210-disk-0,size=6G"}}
	if w := f.do("admin-sub", "POST", nvidiaPath, map[string]any{"serviceId": "svc-pve2", "lines": both[:1]}); w.Code != 409 || errCode(w) != "licence_not_accepted" {
		t.Fatalf("%d %s", w.Code, w.Body)
	}

	// Without a smoke-test network nothing starts, and the yes given with it is not kept.
	if _, err := f.db.C("externalService").SetByID(ctx, "svc-pve2", map[string]any{"config.templateSmoke": map[string]any{}}, nil); err != nil {
		t.Fatal(err)
	}
	if w := f.do("admin-sub", "POST", nvidiaPath, map[string]any{"serviceId": "svc-pve2", "lines": both[:1], "acceptLicence": true}); w.Code != 409 || errCode(w) != "smoke_network_unset" {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	es, err := externalservice.NewService(externalservice.NewRepo(f.db), textcrypt.New("fixture")).Get(ctx, "svc-pve2")
	if err != nil {
		t.Fatal(err)
	}
	if _, accepted := es.PVENvidiaLicence(); accepted {
		t.Error("a refused call kept the yes")
	}

	if yes() != 1 {
		t.Errorf("%d audit rows with the yes after calls that gave none", yes())
	}

	// A job without an image, and an unknown one.
	if w := f.do("admin-sub", "DELETE", nvidiaPath+"/"+v.Images[0].ID, nil); w.Code != 409 || errCode(w) != "not_made" {
		t.Errorf("%d %s", w.Code, w.Body)
	}
	if w := f.do("admin-sub", "DELETE", nvidiaPath+"/nope", nil); w.Code != 404 {
		t.Errorf("%d %s", w.Code, w.Body)
	}
	if w := f.do("support-sub", "DELETE", nvidiaPath+"/"+v.Images[0].ID, nil); w.Code != 403 {
		t.Errorf("%d %s", w.Code, w.Body)
	}
}

// licenceRows counts the audit rows that say that admin-sub gave the yes.
func (f *tlFixture) licenceRows(t *testing.T) (n int) {
	t.Helper()
	evs, err := f.audit.QueryAll(context.Background(), audit.Filter{ResourceType: "TEMPLATE_UPDATES"}, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range evs {
		for _, c := range ev.Changes {
			if c.Field == "licence" && ev.Actor != nil && ev.Actor.ID == "admin-sub" && ev.Outcome == audit.OutcomeSuccess && strings.Contains(fmt.Sprint(c.NewValue), "confirmed by admin-sub") {
				n++
			}
		}
	}
	return n
}

// One of the images cannot be used: the call starts nothing, and keeps neither the yes nor the switch.
func TestNvidiaDriverAllOrNothing(t *testing.T) {
	f := nvidiaFixture(t)
	delete(f.pv.vms[9211].cfg, "name")
	body := map[string]any{"serviceId": "svc-pve", "lines": []string{"ubuntu-2604", "ubuntu-2604-k8s-1.37.4"}, "acceptLicence": true, "geforce": true}
	if w := f.do("admin-sub", "POST", nvidiaPath, body); w.Code != 400 || errCode(w) != "base_unusable" || !strings.Contains(w.Body.String(), "VM 9211") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if v := f.nvidia(t, "admin-sub"); v.Licence != nil || v.GeForce.On || len(v.Images) != 0 {
		t.Fatalf("a refused call kept something: %+v", v)
	}
}

// whileProviderIsLocked starts calls that stop at the lock of the provider's row, runs change in the transaction that has it, and
// answers what the calls got after it ended.
func (f *tlFixture) whileProviderIsLocked(t *testing.T, change func(ctx context.Context) error, calls ...func() *httptest.ResponseRecorder) []*httptest.ResponseRecorder {
	t.Helper()
	ctx := context.Background()
	out := make([]*httptest.ResponseRecorder, len(calls))
	var wg sync.WaitGroup
	if err := f.db.WithTx(ctx, func(tc context.Context) error {
		var es map[string]any
		if _, err := f.db.C("externalService").GetForUpdate(tc, "svc-pve", &es); err != nil {
			return err
		}
		for i, call := range calls {
			wg.Go(func() { out[i] = call() })
		}
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
			n := 0
			if err := f.db.Pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock'`).Scan(&n); err != nil {
				return err
			}
			if n == len(calls) {
				return change(tc)
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("%d of %d calls wait for the row", n, len(calls))
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	return out
}

// A save of the provider that read the row before the first yes, and writes after it, keeps the yes and the switch that came with it.
func TestNvidiaLicenceSurvivesASaveBesideIt(t *testing.T) {
	f := nvidiaFixture(t)
	w := f.whileProviderIsLocked(t, func(tc context.Context) error {
		_, err := f.db.C("externalService").SetByID(tc, "svc-pve", map[string]any{"config.nvidiaDriver": map[string]any{"geforce": true, "licence": map[string]any{"by": "admin-sub", "at": time.Now().UTC()}}}, nil)
		return err
	}, func() *httptest.ResponseRecorder {
		return f.do("admin-sub", "PUT", "/admin/service/svc-pve/configuration", map[string]any{"name": "Renamed", "status": "PUBLIC"})
	})
	if v := f.nvidia(t, "admin-sub"); w[0].Code != 200 || !strings.Contains(w[0].Body.String(), "Renamed") || v.Licence == nil || v.Licence.By != "admin-sub" || !v.GeForce.On {
		t.Fatalf("%d %s: %+v", w[0].Code, w[0].Body, v)
	}
}

// Two first calls at the same time: one job for each line, one yes, and one audit row that says so.
func TestNvidiaLicenceIsConfirmedOnce(t *testing.T) {
	f := nvidiaFixture(t)
	post := func() *httptest.ResponseRecorder {
		return f.do("admin-sub", "POST", nvidiaPath, map[string]any{"serviceId": "svc-pve", "lines": []string{"ubuntu-2604"}, "acceptLicence": true})
	}
	for _, w := range f.whileProviderIsLocked(t, func(context.Context) error { return nil }, post, post) {
		if w.Code != 200 {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
	}
	rows := func() int {
		evs, err := f.audit.QueryAll(context.Background(), audit.Filter{ResourceType: "TEMPLATE_UPDATES"}, 100)
		if err != nil {
			t.Fatal(err)
		}
		return len(evs)
	}
	for deadline := time.Now().Add(5 * time.Second); rows() < 2 && time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
	}
	if v := f.nvidia(t, "admin-sub"); rows() != 2 || f.licenceRows(t) != 1 || len(v.Images) != 1 {
		t.Fatalf("%d audit rows, %d with the yes, %d jobs", rows(), f.licenceRows(t), len(v.Images))
	}
}

// A provider that is added with a yes in its body does not have it: nobody was asked.
func TestNvidiaLicenceIsNotCreated(t *testing.T) {
	f := nvidiaFixture(t)
	w := f.do("admin-sub", "POST", "/admin/service", map[string]any{"name": "New", "config": map[string]any{"provider": "custom",
		"nvidiaDriver": map[string]any{"geforce": true, "licence": map[string]any{"by": "someone", "at": "2020-01-01T00:00:00Z"}}}})
	if w.Code != 200 || strings.Contains(w.Body.String(), "licence") || !strings.Contains(w.Body.String(), `"geforce":true`) {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}

// What the runner reads of a provider. A newer plain image is followed only where the licence is confirmed and the provider is not
// disabled. What config.templates pins is read when it is asked, not when the job began, and an answer that cannot be read is no "no".
func TestNvidiaRunnerReadsTheProvider(t *testing.T) {
	f := nvidiaFixture(t)
	ctx := context.Background()
	providers := externalservice.NewService(externalservice.NewRepo(f.db), textcrypt.New("fixture"))
	run := admin.NvidiaRunner(f.svc, f.jobs, providers, func(es *externalservice.ExternalService) (*pve.Service, error) {
		return &pve.Service{C: f.client, ServiceID: es.ID}, nil
	}, f.db, func(audit.AuditEvent) {}, time.Minute, slog.Default())

	// The site has an image of the plain one before, and nobody has said yes on this provider.
	p := templateupdates.NvidiaPayload{Version: 1, ServiceID: "svc-pve", Node: "pve1", OS: "ubuntu-2604", Variant: "os", BaseVMID: 9199, BaseName: "pc-ubuntu-2604-202611010000", BaseVersion: "202611010000", BuildVersion: "202611020000"}
	if err := f.svc.Nvidia.SaveNvidia(ctx, &templateupdates.NvidiaReceipt{ID: "made", Payload: p, Step: templateupdates.NvidiaSucceeded, VMID: 9501}); err != nil {
		t.Fatal(err)
	}
	f.pv.vms[9501] = &fakeVMRow{node: "pve1", template: true, cfg: map[string]string{"name": p.Name(), "pool": pve.TemplatePool, "tags": p.Tags()}}
	set := func(field string, v any) {
		t.Helper()
		if _, err := f.db.C("externalService").SetByID(ctx, "svc-pve", map[string]any{field: v}, nil); err != nil {
			t.Fatal(err)
		}
	}
	jobs := func() int {
		t.Helper()
		if err := run.Follow(ctx); err != nil {
			t.Fatal(err)
		}
		return len(f.nvidiaJobs(t))
	}
	if n := jobs(); n != 0 {
		t.Fatalf("without the yes to the licence: %d jobs", n)
	}
	set("config.nvidiaDriver", map[string]any{"licence": map[string]any{"by": "admin-sub", "at": time.Now().UTC()}})
	set("status", externalservice.StatusDisabled)
	if n := jobs(); n != 0 {
		t.Fatalf("on a disabled provider: %d jobs", n)
	}
	set("status", "PUBLIC")
	if n := jobs(); n != 1 {
		t.Fatalf("on a provider with the yes: %d jobs", n)
	}

	x, err := run.Build(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	if x.Bounds.Others == nil || x.Import == nil {
		t.Error("the job does not see the VMs of other jobs, or the withdraw of its plain image")
	}
	if pinned, err := x.Pinned(ctx, "pve1", 9501); pinned || err != nil {
		t.Fatal(pinned, err)
	}
	pin := func() *httptest.ResponseRecorder {
		return f.do("admin-sub", "PUT", "/admin/service/svc-pve", map[string]any{"config": map[string]any{"templates": map[string]any{"ubuntu-2604-nvidia": map[string]any{"vmid": 9501, "node": "pve1"}}}})
	}
	// While images are being deleted no save pins one; a save that changes no pin goes on.
	release, ok, err := f.db.TryAdvisoryLock(ctx, templateupdates.NvidiaImagesLock("svc-pve"))
	if !ok || err != nil {
		t.Fatal(ok, err)
	}
	defer release()
	if w := pin(); w.Code != 409 || !strings.Contains(w.Body.String(), "config.templates") {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if w := f.do("admin-sub", "PUT", "/admin/service/svc-pve", map[string]any{"name": "Renamed"}); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	release()
	if w := pin(); w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	if pinned, err := x.Pinned(ctx, "pve1", 9501); !pinned || err != nil {
		t.Errorf("a pin added while the job runs: %v %v", pinned, err)
	}
	if _, err := f.db.C("externalService").DeleteByID(ctx, "svc-pve"); err != nil {
		t.Fatal(err)
	}
	if pinned, err := x.Pinned(ctx, "pve1", 9501); pinned || err == nil {
		t.Errorf("without an answer: %v %v", pinned, err)
	}
}

// A pin that is saved when the delete has read the provider already, and has not looked yet who uses the image, keeps it.
func TestNvidiaDeleteReadsThePinsAtTheEnd(t *testing.T) {
	f := nvidiaFixture(t)
	ctx := context.Background()
	p := templateupdates.NvidiaPayload{Version: 1, ServiceID: "svc-pve", Node: "pve1", OS: "ubuntu-2604", Variant: "os", BaseVMID: 9210, BaseName: "pc-ubuntu-2604-202612010000", BaseVersion: "202612010000", BuildVersion: "202612020000"}
	if err := f.svc.Nvidia.SaveNvidia(ctx, &templateupdates.NvidiaReceipt{ID: "made", Payload: p, Step: templateupdates.NvidiaSucceeded, VMID: 9501}); err != nil {
		t.Fatal(err)
	}
	f.pv.vms[9501] = &fakeVMRow{node: "pve1", template: true, cfg: map[string]string{"name": p.Name(), "pool": pve.TemplatePool, "tags": p.Tags()}}
	pinned := false
	f.pv.onConfig = func(vmid int) {
		if vmid == 9501 && !pinned {
			pinned = true
			if _, err := f.db.C("externalService").SetByID(ctx, "svc-pve", map[string]any{"config.templates": map[string]any{"ubuntu-2604-nvidia": map[string]any{"vmid": 9501, "node": "pve1"}}}, nil); err != nil {
				t.Error(err)
			}
		}
	}
	if w := f.do("admin-sub", "DELETE", nvidiaPath+"/made", nil); !pinned || w.Code != 409 || errCode(w) != "template_in_use" || !strings.Contains(w.Body.String(), "entry ubuntu-2604-nvidia") {
		t.Errorf("pinned %v: %d %s", pinned, w.Code, w.Body)
	}
	if f.pv.vms[9501] == nil {
		t.Error("the image that a pin names was destroyed")
	}
}

func (f *tlFixture) nvidiaJobs(t *testing.T) (ids []string) {
	t.Helper()
	recs, err := f.svc.Nvidia.NvidiaOf(context.Background(), "svc-pve")
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range recs {
		if r.ID != "made" {
			ids = append(ids, r.ID)
		}
	}
	return ids
}
