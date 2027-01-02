package platformlife

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

func TestSandboxImportSwitchAndRender(t *testing.T) {
	var old, next Spec
	if err := json.Unmarshal([]byte(`{"sandbox":{"placement":"shared","templates":{"imports":{"enabled":true}}},"registry":{"enabled":true,"address":"192.0.2.4"}}`), &old); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(`{"sandbox":{"placement":"shared","templates":{"imports":{}}}}`), &next); err != nil {
		t.Fatal(err)
	}
	KeepSandbox(&old, &next)
	if !next.SandboxImports() {
		t.Fatal("omission closed admission")
	}
	var off Spec
	if err := json.Unmarshal([]byte(`{"sandbox":{"placement":"shared","templates":{"imports":{"enabled":false}}}}`), &off); err != nil {
		t.Fatal(err)
	}
	KeepSandbox(&old, &off)
	if off.SandboxImports() {
		t.Fatal("explicit false did not close admission")
	}
	bom, err := Current()
	if err != nil {
		t.Fatal(err)
	}
	in := &Installation{Spec: old}
	if why := in.sandboxImportProblem(bom.BOM); why != "" {
		t.Fatal(why)
	}
	in.Spec.Sandbox.Placement = SandboxSeparate
	if why := in.sandboxImportProblem(bom.BOM); !strings.Contains(why, "require shared") {
		t.Fatalf("separate placement not refused: %q", why)
	}
	in.Spec.Sandbox.Placement = SandboxShared
	unpinned := *bom.BOM
	unpinned.Images.SandboxImport = ""
	if why := in.sandboxImportProblem(&unpinned); !strings.Contains(why, "pin") {
		t.Fatalf("missing worker not refused: %q", why)
	}
	in.Status.Sandbox = &SandboxStatus{Imports: &SandboxImportStatus{Address: "192.0.2.4", Worker: bom.Images.SandboxImport, Ready: true}}
	in.Spec = off
	in.ResetSandboxImportReadiness()
	if check := in.sandboxImportCheck(t.Context(), nil, nil); check == nil || check.Status != CheckOK || check.Message != "Imports are off; installed infrastructure and existing image pulls are retained." {
		t.Fatalf("import-only check changed: %+v", check)
	}
	values := sandboxChartValues(RenderInput{Sandbox: &RenderSandbox{Imports: in.Status.Sandbox.Imports}})
	if in.Status.Sandbox.Imports.Ready || dig(values, "builds", "enabled") != true || str(values, "builds", "importWorkerImage") != bom.Images.SandboxImport {
		t.Fatalf("off discarded prepared resources or stayed ready: %v", values)
	}
}

func TestSandboxImportPreservesManualRegistry(t *testing.T) {
	bom, err := Current()
	if err != nil {
		t.Fatal(err)
	}
	in := &Installation{ID: "installation"}
	in.Spec.Sandbox = sharedSandbox()
	in.Spec.Registry = &RegistrySpec{Enabled: true, Host: "registry.example.org", Address: "192.0.2.4"}
	in.Status.Providers = &ProviderIDs{Sandbox: "svc-sandbox", Registry: "svc-registry"}
	in.Status.Sandbox = &SandboxStatus{Placement: SandboxShared}
	const old = "existing.example.org/t"
	cfg := map[string]any{"provider": "sandbox", ProviderMarker: in.ID, "sandbox": map[string]any{"templateRegistry": old}}
	x := &acq{in: in, full: bom.BOM, r: &Runner{Provider: func(context.Context, string) (*externalservice.ExternalService, error) {
		return &externalservice.ExternalService{Config: cfg}, nil
	}}}
	if err := x.prepareSandboxImports(t.Context()); err != nil || in.importStatus() != nil {
		t.Fatalf("unrequested imports changed preparation: %v", err)
	}
	on := true
	in.Spec.Sandbox.Templates = &SandboxTemplateSpec{Imports: &SandboxTemplateSwitch{Enabled: &on}}
	if check := in.sandboxImportCheck(t.Context(), nil, x.r.Provider); check.Status != CheckFail || !strings.Contains(check.Message, "config.sandbox.templateRegistry") {
		t.Fatalf("Check did not flag the manual registry: %+v", check)
	}
	if err := x.prepareSandboxImports(t.Context()); err == nil || !strings.Contains(err.Error(), "config.sandbox.templateRegistry") || in.importStatus() != nil {
		t.Fatalf("manual registry did not block preparation: %v", err)
	}
	// A provider save can also land between preparation and registration.
	row := map[string]any{"config": cfg}
	binding := map[string]any{"templateRegistry": in.Spec.Registry.Host + "/t", "templateRegistryId": in.Status.Providers.Registry}
	body := map[string]any{"config": map[string]any{"provider": "sandbox", ProviderMarker: in.ID, "sandbox": binding}}
	if _, err := AdoptProvider([]map[string]any{row}, body); err == nil || !strings.Contains(err.Error(), "config.sandbox.templateRegistry") ||
		str(cfg, "sandbox", "templateRegistry") != old || str(cfg, "sandbox", "templateRegistryId") != "" {
		t.Fatalf("adoption did not protect the old binding: %v, %v", cfg, err)
	}
}

func TestSandboxImportPairReadiness(t *testing.T) {
	e := newEnv(t, RunApply)
	ids := &ProviderIDs{Registry: "svc-registry", Sandbox: "svc-sandbox"}
	on := true
	const host, worker = "registry.example.org", "worker"
	e.mutate(func(_ *Run, in *Installation, _ *Secrets) {
		in.Spec.Sandbox = &SandboxSpec{Templates: &SandboxTemplateSpec{Imports: &SandboxTemplateSwitch{Enabled: &on}}}
		in.Spec.Registry = &RegistrySpec{Enabled: true, Host: host}
		in.Status.Sandbox = &SandboxStatus{Imports: &SandboxImportStatus{Worker: worker, Ready: true}}
		in.Status.Providers = ids
	})
	run, in, sec := e.state.snapshot()
	x := &acq{r: e.r, j: e.job, lost: func() bool { return false }, runID: run.ID, run: run, in: in, sec: sec}
	body := func(name, status, kind string, fields map[string]any) map[string]any {
		return map[string]any{"name": name, "status": status, "config": map[string]any{
			"provider": kind, ProviderMarker: in.ID, kind: fields,
		}}
	}
	row := body("images", "DISABLED", "registry", map[string]any{"host": host})
	row["_id"] = ids.Registry
	reg := body("images", "PUBLIC", "registry", map[string]any{"host": host, "templateSandboxId": ids.Sandbox})
	settings := map[string]any{"templateRegistryId": ids.Registry, "templateRegistry": host + "/t", "importWorkerImage": worker, "envd": true, "domain": "sandbox.example.org"}
	sb := body("sandboxes", "PUBLIC", "sandbox", settings)
	e.r.Register = func(_ context.Context, b map[string]any) (string, error) {
		if b["name"] == "sandboxes" {
			return ids.Sandbox, nil
		}
		adopted, err := AdoptProvider([]map[string]any{row}, b)
		return str(adopted, "_id"), err
	}
	e.r.Provider = func(_ context.Context, id string) (*externalservice.ExternalService, error) {
		provider := row
		if id == ids.Sandbox {
			provider = sb
		}
		return &externalservice.ExternalService{ID: id, Status: str(provider, "status"), Config: provider["config"].(map[string]any)}, nil
	}
	err := x.publishSandboxImportPair(t.Context(), ids, reg, sb, false)
	_, after, _ := e.state.snapshot()
	if err == nil || !strings.Contains(err.Error(), "registry provider is disabled") || after.importStatus().Ready ||
		str(row, "status") != "DISABLED" || str(row, "config", "registry", "templateSandboxId") != ids.Sandbox {
		t.Fatalf("disabled registry should retain the binding without readiness: %+v, %v", row, err)
	}
	row["status"] = "PUBLIC"
	if err := x.publishSandboxImportPair(t.Context(), ids, reg, sb, false); err != nil {
		t.Fatal(err)
	}
	_, after, _ = e.state.snapshot()
	if !after.importStatus().Ready {
		t.Fatal("enabled adopted registry did not become ready")
	}
	if check := after.sandboxImportCheck(t.Context(), nil, e.r.Provider); check.Status != CheckOK || check.Message != "Imports requested, prepared and ready." {
		t.Fatalf("enabled registry not ready: %+v", check)
	}
	row["status"] = "DISABLED"
	if check := after.sandboxImportCheck(t.Context(), nil, e.r.Provider); check.Status != CheckWarn || !strings.Contains(check.Message, "registry provider is disabled") {
		t.Fatalf("registry disabled after Apply still shows ready: %+v", check)
	}
	if !after.importStatus().Ready || str(row, "config", "registry", "templateSandboxId") != ids.Sandbox {
		t.Fatal("a status read changed stored readiness or removed the pull binding")
	}
	row["status"] = "PUBLIC"
	for _, tc := range []struct {
		fields map[string]any
		key    string
		value  any
		want   string
	}{
		{sb, "status", "DISABLED", "sandbox provider is disabled"},
		{sb["config"].(map[string]any), "notOffered", []string{"sandbox"}, "does not offer sandboxes"},
		{settings, "envd", false, "envd"},
		{settings, "domain", "", "domain"},
	} {
		old := tc.fields[tc.key]
		tc.fields[tc.key] = tc.value
		if check := after.sandboxImportCheck(t.Context(), nil, e.r.Provider); check.Status != CheckWarn || !strings.Contains(check.Message, tc.want) {
			t.Errorf("%s changed after Apply: %+v", tc.key, check)
		}
		err := x.publishSandboxImportPair(t.Context(), ids, reg, sb, false)
		_, blocked, _ := e.state.snapshot()
		if err == nil || !strings.Contains(err.Error(), tc.want) || blocked.importStatus().Ready || !reflect.DeepEqual(tc.fields[tc.key], tc.value) {
			t.Fatalf("Apply ignored or changed %s: %v", tc.key, err)
		}
		if check := blocked.sandboxImportCheck(t.Context(), nil, e.r.Provider); check.Status != CheckWarn || !strings.Contains(check.Message, tc.want) {
			t.Errorf("Check lost the reason after Apply: %+v", check)
		}
		tc.fields[tc.key] = old
	}
	settings["templateRegistryId"] = "other-registry"
	if check := after.sandboxImportCheck(t.Context(), nil, e.r.Provider); check.Status != CheckWarn {
		t.Fatalf("changed binding still shows ready: %+v", check)
	}
}

func TestSandboxImportProbeRequiresPinnedWorker(t *testing.T) {
	bom, err := Current()
	if err != nil {
		t.Fatal(err)
	}
	worker := bom.Images.SandboxImport
	in := &Installation{Spec: Spec{Registry: &RegistrySpec{Host: "registry.example.org"}}}
	in.Status.Sandbox = &SandboxStatus{Imports: &SandboxImportStatus{Worker: worker, Address: "192.0.2.4"}}
	x := &acq{in: in, run: &Run{ID: "probe"}}
	const pods = "/api/v1/namespaces/" + sandbox.BuildNamespace + "/pods"
	var mu sync.Mutex
	var pod map[string]any
	var pulled bool
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		answer := func(v any) { _ = json.NewEncoder(w).Encode(v) }
		switch r.URL.Path {
		case "/apis/cilium.io/v2/namespaces/" + sandbox.BuildNamespace + "/ciliumnetworkpolicies/build-egress":
			_, _ = w.Write([]byte(`{"specs":[{"egress":[{"toCIDR":["192.0.2.4/32"],"toPorts":[{"ports":[{"port":"443","protocol":"TCP"}]}]}]}]}`))
		case "/api/v1/namespaces/" + sandbox.PrepullNamespace + "/secrets/sandbox-import-worker":
			answer(map[string]any{"data": map[string]string{"image": base64.StdEncoding.EncodeToString([]byte(worker))}})
		case pods:
			if r.Method == http.MethodGet {
				answer(map[string]any{"items": []any{}})
				return
			}
			if err := json.NewDecoder(r.Body).Decode(&pod); err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusCreated)
			answer(pod)
		case pods + "/import-check-probe":
			if pod == nil {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			containers, _ := dig(pod, "spec", "containers").([]any)
			status := []any{map[string]any{"name": "check", "state": map[string]any{"terminated": map[string]any{"exitCode": 0}}}}
			phase := "Succeeded" // A base-only probe would report success.
			if slices.ContainsFunc(containers, func(c any) bool {
				return dig(c, "name") == "worker" && dig(c, "image") == worker && dig(c, "imagePullPolicy") == "Always"
			}) {
				phase = "Pending"
				state := map[string]any{"waiting": map[string]any{"reason": "ImagePullBackOff"}}
				if pulled {
					phase = "Failed" // The no-argument worker exits 1 after starting.
					state = map[string]any{"terminated": map[string]any{"exitCode": 1, "message": "expected project, immutable source, destination and operator policy"}}
				}
				status = append(status, map[string]any{"name": "worker", "state": state})
			}
			pod["status"] = map[string]any{"phase": phase, "containerStatuses": status}
			answer(pod)
		default:
			t.Errorf("unexpected API request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	cfg, err := kamajik8s.BuildKubeconfig("fixture", srv.URL, ca, "fixture-only")
	if err != nil {
		t.Fatal(err)
	}
	client, err := kamajik8s.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := x.probeSandboxImport(t.Context(), client, cfg, false); err == nil {
		t.Fatal("probe passed before it ran")
	}
	if err := x.probeSandboxImport(t.Context(), client, cfg, false); err == nil {
		t.Fatal("a passing registry challenge hid the worker pull failure")
	}
	mu.Lock()
	pulled = true
	mu.Unlock()
	if err := x.probeSandboxImport(t.Context(), client, cfg, false); err != nil {
		t.Fatalf("worker execution and registry challenge should pass: %v", err)
	}
}

func TestSandboxImportsReadyWhileRunWaitsForCapacity(t *testing.T) {
	bom, err := Current()
	if err != nil {
		t.Fatal(err)
	}
	registryAnswers(t, time.Now().AddDate(0, 1, 0), nil)
	const address = "192.0.2.4"
	worker := bom.Images.SandboxImport
	var ca []byte
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/portal:6443")
		switch path {
		case seedNS + sandboxNamespace + "/secrets/" + sandboxPortalToken, seedNS + sandboxNamespace + "/secrets/" + sandboxFirewallToken:
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string][]byte{"ca.crt": ca, "token": []byte("fixture-only")}})
		case "/api/v1/nodes":
			_ = json.NewEncoder(w).Encode(map[string]any{"items": []any{map[string]any{
				"metadata": map[string]any{"name": "worker", "labels": sandbox.BuildNodeSelector()},
				"status": map[string]any{"allocatable": map[string]any{"cpu": "2", "memory": "4Gi", "ephemeral-storage": "20Gi"},
					"conditions": []any{map[string]any{"type": "Ready", "status": "True"}}},
			}}})
		case "/api/v1/pods":
			_, _ = w.Write([]byte(`{"items":[{"spec":{"nodeName":"worker","containers":[{"resources":{"requests":{"cpu":"2"}}}]},"status":{"phase":"Running"}}]}`))
		case "/apis/cilium.io/v2/namespaces/" + sandbox.BuildNamespace + "/ciliumnetworkpolicies/build-egress":
			_, _ = w.Write([]byte(`{"specs":[{"egress":[{"toCIDR":["` + address + `/32"],"toPorts":[{"ports":[{"port":"443","protocol":"TCP"}]}]}]}]}`))
		case seedNS + sandbox.PrepullNamespace + "/secrets/sandbox-import-worker":
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string][]byte{"image": []byte(worker)}})
		case seedNS + sandbox.BuildNamespace + "/pods":
			_, _ = w.Write([]byte(`{"items":[]}`))
		case seedNS + sandbox.BuildNamespace + "/pods/import-check-pr-1":
			_, _ = w.Write([]byte(`{"spec":{"containers":[{"name":"worker","image":"` + worker + `"}]},"status":{"phase":"Failed","containerStatuses":[{"name":"check","state":{"terminated":{"exitCode":0}}},{"name":"worker","state":{"terminated":{"exitCode":1,"message":"expected project, immutable source, destination and operator policy"}}}]}}`))
		default:
			t.Errorf("unexpected API request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	ca = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	cfg, err := kamajik8s.BuildKubeconfig("fixture", srv.URL, ca, "fixture-only")
	if err != nil {
		t.Fatal(err)
	}
	wl, err := kamajik8s.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	e := newEnv(t, RunApply)
	ids := &ProviderIDs{Registry: "svc-registry", Sandbox: "svc-sandbox"}
	on := true
	e.mutate(func(_ *Run, in *Installation, sec *Secrets) {
		in.Spec.Clusters[0].Endpoint = strings.TrimPrefix(srv.URL, "https://") + "/portal"
		in.Spec.Sandbox, in.Spec.Registry = sharedSandbox(), withRegistry()
		in.Spec.Registry.Address = address
		in.Spec.Sandbox.Templates = &SandboxTemplateSpec{Imports: &SandboxTemplateSwitch{Enabled: &on}, Builds: &SandboxTemplateSwitch{Enabled: &on}}
		in.Spec.Sandbox.Count = 1
		in.Status.BOM = &BOMRef{Release: bom.Release, SHA256: bom.SHA256}
		in.Status.Sandbox, in.Status.Registry, in.Status.Providers = &SandboxStatus{Placement: SandboxShared, Count: 1}, &RegistryStatus{}, ids
		sec.Registry = &RegistrySecrets{}
	})
	run, in, sec := e.state.snapshot()
	es, err := e.r.Provider(t.Context(), in.ServiceID)
	if err != nil {
		t.Fatal(err)
	}
	providers := map[string]*externalservice.ExternalService{}
	e.r.Provider = func(_ context.Context, id string) (*externalservice.ExternalService, error) {
		return providers[id], nil
	}
	e.r.Register = func(_ context.Context, body map[string]any) (string, error) {
		id := "svc-" + str(body, "config", "provider")
		providers[id] = &externalservice.ExternalService{ID: id, Status: "PUBLIC", Config: body["config"].(map[string]any)}
		return id, nil
	}
	x := &acq{r: e.r, j: e.job, lost: func() bool { return false }, runID: run.ID, run: run, in: in, sec: sec, es: es, full: bom.BOM}
	if check := in.sandboxImportCheck(t.Context(), wl, e.r.Provider); check.Status != CheckWarn {
		t.Errorf("preflight blocked digest imports: %+v", check)
	}
	for pass := range 2 {
		if err := x.prepareSandboxImports(t.Context()); err != nil {
			t.Fatal(err)
		}
		if pass > 0 && !x.in.importStatus().Ready {
			t.Error("preparing a later pass closed imports")
		}
		err := x.registerSandboxImports(t.Context(), wl)
		if err == nil || !strings.Contains(err.Error(), "Sandbox build capacity:") {
			t.Fatalf("expected RUN capacity wait, got %v", err)
		}
		if st := x.in.importStatus(); !st.Ready || st.BuildsReady {
			t.Errorf("pass %d: want only imports ready, got %+v", pass+1, st)
		}
	}
	x.in.Spec.Sandbox.Templates.Imports = nil
	if check := x.in.sandboxImportCheck(t.Context(), wl, e.r.Provider); check.Status != CheckFail {
		t.Errorf("RUN-only preflight should still fail without growth: %+v", check)
	}
	x.in.Spec.Sandbox.Count = 2
	if check := x.in.sandboxImportCheck(t.Context(), wl, e.r.Provider); !OK([]Check{*check}) || check.Status != CheckWarn {
		t.Errorf("RUN-only preflight should let Apply add a worker: %+v", check)
	}
	e.r.Register = func(context.Context, map[string]any) (string, error) {
		t.Fatal("RUN-only registration published without capacity")
		return "", nil
	}
	if err := x.registerSandboxImports(t.Context(), wl); err == nil || !strings.Contains(err.Error(), "Sandbox build capacity:") {
		t.Fatalf("RUN-only registration should still wait: %v", err)
	}
}

func TestSandboxRunRetryWhileWorkersArePending(t *testing.T) {
	sb := sharedSandbox()
	sb.Count = 2
	on := true
	sb.Templates = &SandboxTemplateSpec{Builds: &SandboxTemplateSwitch{Enabled: &on}}
	p := sandboxPlatform(t, RunApply, sb)
	p.mutate(func(run *Run, in *Installation, _ *Secrets) {
		in.Spec.Registry = withRegistry()
		in.Status.BOM = &run.BOM
		in.Status.Sandbox = &SandboxStatus{Placement: SandboxShared, Count: 1}
	})
	worker := func(name string, taints ...any) {
		n := meta(name, sandbox.BuildNodeSelector())
		n["spec"] = map[string]any{"taints": taints}
		n["status"] = map[string]any{"allocatable": map[string]any{"cpu": "2", "memory": "4Gi", "ephemeral-storage": "20Gi"},
			"conditions": []any{map[string]any{"type": "Ready", "status": "True"}}}
		p.wl.put("/api/v1/nodes/"+name, n)
	}
	occupy := func(name string) {
		p.wl.put(seedNS+"test/pods/busy-"+name, map[string]any{
			"spec":   map[string]any{"nodeName": name, "containers": []any{map[string]any{"resources": map[string]any{"requests": map[string]any{"cpu": "2"}}}}},
			"status": map[string]any{"phase": "Running"},
		})
	}
	const first, second = "pc-platform-sandbox-pve1", "pc-platform-sandbox-second"
	worker(first)
	occupy(first)
	p.upTo(stageSeedPlatform)
	p.until(8)
	if s := p.stage(stageCluster); s.State != StageWaiting || !strings.Contains(s.Message, "5 of 6 machines are Running (5 exist)") {
		t.Fatalf("cluster should wait for the second worker: %+v", s)
	}
	p.mutate(func(run *Run, _ *Installation, _ *Secrets) { run.CancelRequested = true })
	p.once()
	failed, in, sec := p.state.snapshot()
	if failed.State != RunCancelled || in.Status.Sandbox.Count != 2 {
		t.Fatalf("cancelled run should leave the requested count recorded: %s, %+v", failed.State, in.Status.Sandbox)
	}

	x := &acq{in: in, sec: sec}
	_, wl, err := x.clusters(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	p.r.Preflight = func(ctx context.Context, in *Installation) ([]Check, error) {
		return []Check{*in.sandboxImportCheck(ctx, wl, p.r.Provider)}, nil
	}
	// Run only stage 1 of the next Apply. The second worker still does not exist.
	retry := &Run{ID: "pr-2", InstallationID: in.ID, Kind: RunApply, State: RunQueued, BOM: failed.BOM,
		Stages: []Stage{{ID: StageValidate, State: StagePending}}}
	p.state.put(retry, in, sec)
	p.job.Payload, _ = json.Marshal(Payload{Version: 1, RunID: retry.ID, InstallationID: in.ID})
	p.once()
	stage := p.stage(StageValidate)
	if check := item(stage, "sandbox-imports"); stage.State != StageDone || check == nil || check.State != CheckWarn {
		t.Errorf("Retry should pass stage 1 with a warning: %+v", stage)
	}

	worker(second, taint(UnsecuredTaintKey))
	if check := in.sandboxImportCheck(t.Context(), wl, p.r.Provider); check.Status != CheckWarn {
		t.Errorf("the second worker is Ready but still unsecured: %+v", check)
	}
	worker(second)
	occupy(second)
	in.Spec.Sandbox.Count = 3
	in.Spec.Sandbox.Autoscale = &Autoscale{Enabled: true, Min: 2, Max: 3}
	if check := in.sandboxImportCheck(t.Context(), wl, p.r.Provider); check.Status != CheckFail {
		t.Errorf("the configured minimum of secured workers is present but full: %+v", check)
	}
}

func TestSandboxRunSwitchIndependentOfImports(t *testing.T) {
	on, off := true, false
	old := Spec{Sandbox: &SandboxSpec{Placement: SandboxShared, Templates: &SandboxTemplateSpec{Builds: &SandboxTemplateSwitch{Enabled: &on}}}}
	next := Spec{Sandbox: &SandboxSpec{Placement: SandboxShared, Templates: &SandboxTemplateSpec{Imports: &SandboxTemplateSwitch{Enabled: &off}}}}
	KeepSandboxTemplateSwitches(&old, &next)
	if !next.SandboxBuilds() || next.SandboxImports() || !next.SandboxWorkers() {
		t.Fatal("an import edit changed RUN admission")
	}
	both := Spec{Sandbox: &SandboxSpec{Placement: SandboxShared, Templates: &SandboxTemplateSpec{Imports: &SandboxTemplateSwitch{Enabled: &on}}}}
	KeepSandboxTemplateSwitches(&next, &both)
	offRun := Spec{Sandbox: &SandboxSpec{Placement: SandboxShared, Templates: &SandboxTemplateSpec{Builds: &SandboxTemplateSwitch{Enabled: &off}}}}
	KeepSandboxTemplateSwitches(&both, &offRun)
	if offRun.SandboxBuilds() || !offRun.SandboxImports() {
		t.Fatal("explicit RUN opt-out changed imports")
	}
	in := Installation{Spec: next}
	in.Spec.Sandbox.Placement = SandboxSeparate
	if why := in.sandboxImportProblem(nil); !strings.Contains(why, "shared") {
		t.Fatalf("separate placement: %s", why)
	}
}
