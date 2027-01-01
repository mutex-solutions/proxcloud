package metal_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/mutex-solutions/proxcloud/internal/config"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/admin"
	"github.com/mutex-solutions/proxcloud/internal/platform/adminapi"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/metal"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func TestMetalHostHTTP(t *testing.T) {
	b, in, log := hostBench(t)
	media, site := metal.HostMediaForTest(t, true)
	b.runner.HostMedia, b.runner.Hosts = media, &site
	j := hostClusterBench(t, b, in)
	events := audit.NewService(audit.NewRepo(b.db), slog.New(slog.NewTextHandler(log, nil)))
	if err := user.NewRepo(b.db).EnsureIndexes(b.ctx); err != nil {
		t.Fatal(err)
	}
	for sub, role := range map[string]string{"manager": "ADMIN", "reader": "SUPPORT"} {
		if _, err := b.db.C("adminPermission").InsertOne(b.ctx, pgdoc.M{"_id": sub, "role": role}); err != nil {
			t.Fatal(err)
		}
	}
	const machine, console = "/admin-api/v1/metal", "/api/v1/admin/metal"
	makeRouter := func(svc *metal.HostService) *chi.Mux {
		h := adminapi.NewHandler(b.db, nil, nil, b.es, events, "machine", "client")
		h.SetMetal(b.store)
		site := &config.MetalSite{Engine: &config.MetalEngine{URL: "https://engine.example", Username: hostLogin, PasswordFile: "/srv/fixture-hidden-path/login"}}
		if svc != nil {
			site.Hosts = &config.MetalHosts{ISO: "/srv/fixture-hidden-path/pve.iso"}
			h.SetMetalHosts(svc)
		}
		h.SetMetalStock(site)
		a := admin.NewHandler(admin.NewRepo(b.db), nil, nil, nil, nil, nil, nil, nil, events, b.es, "", "", "")
		a.SetMetalRoutes(h.MetalRoutes)
		r := chi.NewRouter()
		r.Route("/api/v1", a.Routes)
		r.Route("/admin-api/v1", h.Routes)
		return r
	}
	replica := *j.svc
	// Distinct handler and service, backed by the same database; neither retains request state.
	r1, r2 := makeRouter(j.svc), makeRouter(&replica)
	off := makeRouter(nil)
	readOnly := replica
	readOnly.ReadOnly = true
	readOnlyRouter := makeRouter(&readOnly)
	machineActor := &httpx.RequestContext{SigV4KeyID: "installer-key"}
	manager := &httpx.RequestContext{Sub: "manager"}
	reader := &httpx.RequestContext{Sub: "reader"}
	noLeak := func(text string, secrets ...string) {
		t.Helper()
		for _, s := range append(secrets, bmcPassword, hostLogin, "fixture-hidden-path", "/metal/iso/", "root_hash", "bmc_secret", "bmc_password", "bmc_username") {
			if s != "" && strings.Contains(text, s) {
				t.Fatal("host output contained write-only data")
			}
		}
	}
	var transcript strings.Builder
	do := func(r http.Handler, actor *httpx.RequestContext, method, path, body string, status int) string {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req.WithContext(httpx.WithRC(b.ctx, actor)))
		ans := w.Body.String()
		transcript.WriteString(ans)
		noLeak(ans)
		if w.Code != status {
			t.Fatalf("%s %s: %d %s; want %d", method, path, w.Code, ans, status)
		}
		return ans
	}
	asJSON := func(v any) string {
		data, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	read := func(raw string, state metal.HostState) metal.Host {
		t.Helper()
		var result struct{ Data metal.Host }
		if err := json.Unmarshal([]byte(raw), &result); err != nil || result.Data.State != state || result.Data.ID == "" {
			t.Fatalf("expected %s host, got %s (%v)", state, raw, err)
		}
		return result.Data
	}
	if err := chi.Walk(r1, func(method, pattern string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if !strings.Contains(pattern, "/metal/hosts") {
			return nil
		}
		path := strings.ReplaceAll(pattern, "{id}", "unknown")
		actor := manager
		if strings.HasPrefix(path, machine) {
			actor = machineActor
		}
		do(off, actor, method, path, "", 404)
		do(r1, reader, method, path, "", 403)
		if method == http.MethodPost {
			for _, invalid := range []string{`{"unexpected":true}`, `null`, `{} {}`} {
				do(r1, actor, method, path, invalid, 400)
			}
			do(readOnlyRouter, actor, method, path, "", 409)
		}
		if strings.Contains(pattern, "{id}") {
			body := ""
			switch {
			case strings.HasSuffix(path, "/stop"):
				body = `{"reason":"join did not finish"}`
			case strings.HasSuffix(path, "/install"):
				body = `{"serial":"S1","root_disk":"D1","check":1}`
			}
			do(r1, actor, method, path, body, 404)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if got := do(r1, manager, "GET", console+"/site", "", 200); !strings.Contains(got, `"iso":"pve.iso"`) {
		t.Fatal("site did not show the image file name")
	}
	do(r1, manager, "GET", console+"/stock", "", 404)
	do(r1, machineActor, "GET", machine+"/hosts?limit=invalid", "", 400)
	do(r1, machineActor, "POST", machine+"/hosts", `{}`, 400)
	h := read(do(r1, machineActor, "POST", machine+"/hosts", asJSON(in), 201), metal.HostChecking)
	b.m.ID = h.ID
	mp, cp := machine+"/hosts/"+h.ID, console+"/hosts/"+h.ID
	do(r1, manager, "POST", console+"/hosts", asJSON(in), 409)
	do(r2, manager, "POST", cp+"/join", "", 409)
	do(r2, manager, "POST", cp+"/stop", `{"reason":""}`, 400)
	do(r2, manager, "POST", cp+"/stop", `{"reason":"not joining"}`, 409)
	do(r2, manager, "POST", cp+"/retry", "", 409)
	do(r2, manager, "POST", cp+"/cancel", "", 409)
	var encrypted, hash string
	if err := b.db.Pool.QueryRow(b.ctx, `SELECT bmc_secret FROM metal_machines WHERE id=$1`, h.ID).Scan(&encrypted); err != nil || encrypted == "" {
		t.Fatal("missing encrypted fixture credential", err)
	}
	b.drain()
	h = read(do(r2, manager, "GET", cp, "", 200), metal.HostChecked)
	if h.Found == nil || len(h.Found.Disks) != 1 {
		t.Fatalf("missing discovered disk: %+v", h.Found)
	}
	approve := asJSON(metal.HostApproval{Serial: h.Serial, Check: h.Found.Check, RootDisk: h.Found.Disks[0].Serial})
	do(r1, manager, "POST", cp+"/install", `{"serial":"wrong"}`, 409)
	read(do(r1, manager, "POST", cp+"/install", approve, 202), metal.HostInstalling)
	if err := b.db.Pool.QueryRow(b.ctx, `SELECT root_hash FROM metal_hosts WHERE machine_id=$1`, h.ID).Scan(&hash); err != nil || hash == "" {
		t.Fatal("missing fixture hash", err)
	}
	noLeak(do(r2, machineActor, "POST", mp+"/install", approve, 202), encrypted, hash)
	for range 40 {
		if readHost(t, b).Step == "host_install_run" {
			break
		}
		b.hostStep()
	}
	b.ageWork("installerStarted", "20 minutes")
	b.hostPower("power off")
	b.hostStep()
	b.ageWork("offSince", "61 seconds")
	b.hostStep()
	for range 20 {
		if readHost(t, b).State == metal.HostInstalled {
			break
		}
		b.hostStep()
	}
	read(do(r2, machineActor, "GET", mp, "", 200), metal.HostInstalled)
	j.cluster.set(func() { j.cluster.fail = "/cluster/status" })
	if got := do(r2, machineActor, "POST", mp+"/join", "", 502); !strings.Contains(got, "could not read the cluster members") {
		t.Fatal(got)
	}
	j.cluster.set(func() { j.cluster.fail = "" })
	if !read(do(r2, machineActor, "POST", mp+"/join", "", 200), metal.HostJoining).Closed {
		t.Fatal("join did not close placement")
	}
	read(do(r1, manager, "POST", cp+"/join", `{}`, 200), metal.HostJoining)
	do(r2, machineActor, "POST", mp+"/test", "", 409)
	do(r1, manager, "POST", cp+"/open", "", 409)
	read(do(r2, machineActor, "POST", mp+"/stop", `{"reason":"join postponed"}`, 200), metal.HostStopped)
	read(do(r1, manager, "POST", cp+"/retry", "", 202), metal.HostJoining)
	j.joined()
	j.svc.Runner.Fleet = testFleet{{ServiceID: "pve", Node: "member", Address: "198.51.100.2"},
		{ServiceID: "pve", Node: in.Node, Address: in.Address}}
	release := make(chan struct{})
	run := j.svc.RunTest
	j.svc.RunTest = func(ctx context.Context, h metal.Host, save func(metal.HostTest) error) {
		select {
		case <-release:
			run(ctx, h, save)
		case <-time.After(5 * time.Second):
		}
	}
	read(do(r1, manager, "POST", cp+"/test", "", 202), metal.HostTesting)
	read(do(r2, machineActor, "POST", mp+"/test", "", 202), metal.HostTesting)
	if !slices.Equal(j.places(), []string{"member"}) {
		t.Fatal("placement sees a node under test")
	}
	close(release)
	if got := j.ended(); got.State != metal.HostTested || j.tests.Load() != 1 {
		t.Fatalf("test result: %s; runs: %d", got.State, j.tests.Load())
	}
	noLeak(do(r2, machineActor, "GET", mp, "", 200), encrypted, hash)
	read(do(r2, machineActor, "POST", mp+"/open", "", 200), metal.HostOpen)
	read(do(r1, manager, "POST", cp+"/open", "", 200), metal.HostOpen)
	do(r2, machineActor, "POST", mp+"/cancel", "", 409)
	if !slices.Equal(j.places(), []string{"member", "new-node"}) {
		t.Fatal("open node not available to placement")
	}
	second := in
	second.Node, second.Serial, second.DataMAC, second.Address = "spare-node", "spare-chassis", "02:00:00:00:01:03", "198.51.100.18"
	b.engine.serial, b.engine.mac = second.Serial, second.DataMAC
	b.engine.disks[0].Serial = "spare-disk"
	b.engine.power = "power off" // the new server has no engine record yet
	spare := read(do(r2, machineActor, "POST", machine+"/hosts", asJSON(second), 201), metal.HostChecking)
	b.drain()
	sp := machine + "/hosts/" + spare.ID + "/cancel"
	read(do(r2, machineActor, "POST", sp, "", 200), metal.HostCancelled)
	read(do(r2, machineActor, "POST", sp, "", 200), metal.HostCancelled)
	for i, id := range []string{spare.ID, h.ID} {
		path := machine + "/hosts?limit=1"
		if i == 1 {
			path += "&marker=" + h.ID
		}
		var page struct {
			Data []metal.Host
			Next string `json:"next_marker"`
		}
		got := do(readOnlyRouter, machineActor, "GET", path, "", 200)
		noLeak(got, encrypted, hash)
		if err := json.Unmarshal([]byte(got), &page); err != nil || len(page.Data) != 1 || page.Data[0].ID != id || (i == 0 && page.Next != h.ID) || (i == 1 && page.Next != "") {
			t.Fatalf("wrong page: %s", got)
		}
	}
	// Two enrollments and seven updates. Repeats and denied requests do not add a row.
	for range 100 {
		rows, err := events.QueryAll(b.ctx, audit.Filter{ResourceType: audit.ResourceProxmoxHost}, 100)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) < 9 {
			time.Sleep(20 * time.Millisecond)
			continue
		}
		noLeak(transcript.String()+asJSON(rows)+log.String(), encrypted, hash)
		var creates, approvals int
		for _, row := range rows {
			if row.ResourceID != h.ID && row.ResourceID != spare.ID || row.ResourceDisplayName == "" || len(row.Changes) == 0 || row.Changes[0].Field != "state" {
				t.Fatal("audit row missing host identity or state")
			}
			if row.Action == "CREATE" {
				creates++
			}
			if len(row.Changes) == 3 && row.Changes[1].NewValue == h.Serial && row.Changes[2].NewValue == "new-disk" {
				approvals++
			}
		}
		if len(rows) != 9 || creates != 2 || approvals != 1 {
			t.Fatalf("audit rows=%d creates=%d approvals=%d; want 9, 2, 1", len(rows), creates, approvals)
		}
		return
	}
	t.Fatal("host audit rows did not arrive")
}
