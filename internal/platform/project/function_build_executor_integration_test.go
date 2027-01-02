//go:build integration

package project

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
)

// A site whose live build policy no longer matches the last successful Apply.
type buildpacksPolicyDrift struct {
	portImportAPI
	reads int
}

func (a *buildpacksPolicyDrift) GetCR(context.Context, string, string, string, string, string) (map[string]any, error) {
	a.reads++
	return nil, nil
}
func (*buildpacksPolicyDrift) DryRunCreatePod(context.Context, string, map[string]any) error {
	panic("unexpected admission check after policy mismatch")
}
func (*buildpacksPolicyDrift) CreateCoreUID(context.Context, string, map[string]any) (string, error) {
	panic("unexpected pod write after policy mismatch")
}

func newBuildpacksEnv(t *testing.T) (*fnEnv, *platformlife.Installation, *buildpacksPolicyDrift) {
	t.Helper()
	e := newFnEnv(t)
	h, ctx := e.h, e.ctx
	pins := installedBuildpacksImages(t)
	var in platformlife.Installation
	if err := json.Unmarshal([]byte(functionBuildSiteJSON), &in); err != nil {
		t.Fatal(err)
	}
	in.ID, in.ServiceID = "pi-01234567", "pve"
	builds := in.Spec.Sandbox.Functions.Builds
	builds.AcknowledgeSharedNode, builds.Buildpacks = true, true
	probe := in.Status.Sandbox.Functions.BuildProbe
	probe.FetchImage = pins.FunctionFetch
	providers := e.db.C("externalService")
	provider := func(id, kind string, cfg pgdoc.M, secret any) *externalservice.ExternalService {
		t.Helper()
		config := pgdoc.M{"provider": kind, "platformInstallationId": in.ID, kind: cfg}
		if kind == "proxmox" {
			config = pgdoc.M{"provider": kind, "sandbox": cfg, "firewallEnforced": externalservice.PVEFirewallEnforced{OK: true, At: time.Now()}}
		}
		es := &externalservice.ExternalService{ID: id, Type: externalservice.TypeCloud, Status: externalservice.StatusPublic, Config: config, Secret: h.esSvc.EncryptSecret(secret)}
		if err := providers.Upsert(ctx, id, es); err != nil {
			t.Fatal(err)
		}
		stored, err := h.esSvc.Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return stored
	}
	sb := provider("s", "sandbox", pgdoc.M{"domain": "fn.example", "mode": "shared", "functions": fnBlock()}, nil)
	reg := provider("r", "registry", pgdoc.M{"host": in.Spec.Registry.Host, "functions": true}, lifecyclePreviewService(t).Secret)
	pve := provider("pve", "proxmox", pgdoc.M{"platformInstallationId": in.ID, "mode": "shared", "pool": "workers", "deny": []string{in.Spec.Network.Prefix},
		"registry": pgdoc.M{"address": in.Spec.Registry.Address, "port": 443}}, nil)
	probe.SandboxGeneration, probe.RegistryGeneration, probe.FirewallGeneration = sb.ObservationGeneration, reg.ObservationGeneration, pve.FunctionBuildFirewallGeneration()
	sites := e.db.C("platformInstallation")
	if err := sites.Ensure(ctx); err != nil {
		t.Fatal(err)
	}
	saveBuildpacksSite(e, &in)
	api := &buildpacksPolicyDrift{}
	h.SetSandbox(func(es *externalservice.ExternalService) (*sandbox.Service, error) {
		return sandbox.NewWithAPI(api, es.SandboxConfig(), es.ID), nil
	})
	h.ConfigureManagedFunctionBuildExecutor(true)
	return e, &in, api
}

func saveBuildpacksSite(e *fnEnv, in *platformlife.Installation) {
	e.t.Helper()
	if err := e.db.C("platformInstallation").Upsert(e.ctx, in.ID, in); err != nil {
		e.t.Fatal(err)
	}
}

func TestFunctionBuildQualificationSurvivesProviderSync(t *testing.T) {
	e, in, _ := newBuildpacksEnv(t)
	h, ctx := e.h, e.ctx
	h.buildProjects = map[string]bool{"p": true}
	job := FunctionBuildJob{ProjectID: "p", ServiceID: "s", RegistryID: "r", Dockerfile: "Dockerfile", Destination: in.Spec.Registry.Host + "/p/functions/fn:proxcloud-b-a"}
	sb, err := h.esSvc.Get(ctx, job.ServiceID)
	if err != nil {
		t.Fatal(err)
	}
	x := managedFunctionExecutor{h: h}
	check := func(want error) {
		t.Helper()
		if _, _, err := x.offered(ctx, job, sb); !errors.Is(err, want) {
			t.Fatalf("dispatch eligibility: got %v, want %v", err, want)
		}
	}
	check(nil)
	// Write the same observations that a successful scheduled sync refreshes.
	now := time.Now().Add(15 * time.Minute)
	if err := h.esSvc.SetPVEFirewallEnforced(ctx, in.ServiceID, externalservice.PVEFirewallEnforced{OK: true, At: now}); err != nil {
		t.Fatal(err)
	}
	if err := h.esSvc.SetPVENetworkChanges(ctx, in.ServiceID, externalservice.PVENetworkChanges{OK: true, At: now}); err != nil {
		t.Fatal(err)
	}
	check(nil)
	providers := e.db.C("externalService")
	if _, err := providers.SetByID(ctx, in.ServiceID, pgdoc.M{"config.network": pgdoc.M{"blockedCidrs": []string{"192.0.2.128/25"}}}, nil); err != nil {
		t.Fatal(err)
	}
	check(sandbox.ErrFunctionBuildFence)
	if _, err := providers.SetByID(ctx, in.ServiceID, nil, []string{"config.network"}); err != nil {
		t.Fatal(err)
	}
	check(nil)
	if err := h.esSvc.SetPVEFirewallEnforced(ctx, in.ServiceID, externalservice.PVEFirewallEnforced{OK: false, At: now}); err != nil {
		t.Fatal(err)
	}
	check(sandbox.ErrFunctionBuildFence)
}

func TestFunctionBuildpacksOffered(t *testing.T) {
	e, in, api := newBuildpacksEnv(t)
	h, ctx := e.h, e.ctx
	reg, err := h.esSvc.Get(ctx, "r")
	if err != nil {
		t.Fatal(err)
	}
	providers := e.db.C("externalService")
	builds, probe := in.Spec.Sandbox.Functions.Builds, in.Status.Sandbox.Functions.BuildProbe
	save := func() { saveBuildpacksSite(e, in) }
	h.buildProjects = map[string]bool{"p": true}
	binding := pgdoc.M{"serviceId": "r", "region": "east"}
	p := &Project{ID: "p", Status: StatusEnabled, Services: []any{pgdoc.M{"serviceId": "s", "region": "east"}, binding}}
	check := func(reason string, want bool) {
		t.Helper()
		if h.functionBuildpacksOffered(ctx, p, "s") != want {
			t.Fatalf("%s: want offer %t", reason, want)
		}
	}
	check("qualified", true)
	p.Status = StatusDisabled
	check("disabled project", false)
	p.Status = StatusEnabled
	h.buildProjects["p"] = false
	check("project not allowed", false)
	h.buildProjects["p"] = true
	h.SetFunctionScheduler(false)
	check("scheduler off", false)
	h.SetFunctionScheduler(true)
	h.SetFunctionBillingExternal(true)
	check("functions not offered", false)
	h.SetFunctionBillingExternal(false)
	h.SetFunctionBuildExecutor(nil, 1)
	check("no executor", false)
	h.ConfigureManagedFunctionBuildExecutor(false)
	check("observer only", false)
	h.ConfigureManagedFunctionBuildExecutor(true)
	binding["region"] = "west"
	check("different region", false)
	binding["region"], binding["serviceId"] = "east", "another"
	check("detached registry", false)
	binding["serviceId"] = "r"
	for _, owner := range []string{"pi-76543210", in.ID} {
		reg.Config["platformInstallationId"] = owner
		if _, err := providers.SetByID(ctx, reg.ID, pgdoc.M{"config": reg.Config}, nil); err != nil {
			t.Fatal(err)
		}
		check("registry ownership", owner == in.ID)
	}
	probe.RegistryGeneration = "stale"
	save()
	check("stale registry", false)
	probe.RegistryGeneration = reg.ObservationGeneration
	save()
	check("qualified again", true)
	if api.reads != 0 || len(e.cluster.calls) != 0 {
		t.Fatal("static offer contacted the cluster")
	}

	job := FunctionBuildJob{ProjectID: p.ID, ServiceID: "s", RegistryID: "r", BuildMethod: sandbox.FunctionBuildpacksMethod,
		FunctionID: "fn", BuildID: "b", AttemptID: "a", Destination: in.Spec.Registry.Host + "/p/functions/fn:proxcloud-b-a", Commit: strings.Repeat("a", 40)}
	if _, err := h.buildExecutor.Start(ctx, job, "https://codeload.github.com/fixture", []byte("fixture")); !errors.Is(err, sandbox.ErrFunctionBuildFence) || api.reads != 1 {
		t.Fatalf("start did not enforce live policy: %v (%d reads)", err, api.reads)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if on, stop := h.buildOffer(cancelled, job); on || stop || h.functionBuildpacksOffered(cancelled, p, "s") {
		t.Fatal("failed read enabled or stopped work")
	}
	builds.Buildpacks = false
	in.Status.Sandbox.Functions.BuildProbe = nil
	save()
	check("opted out", false)
	if on, stop := h.buildOffer(ctx, job); on || !stop {
		t.Fatal("opt-out did not stop Buildpacks immediately")
	}
	if obs, err := h.buildExecutor.Observe(ctx, job); err != nil || !obs.Missing {
		t.Fatal("opt-out blocked observation", err)
	}
	job.BuildMethod, job.Dockerfile = "", "Dockerfile"
	if on, stop := h.buildOffer(ctx, job); !on || stop {
		t.Fatal("Buildpacks opt-out withdrew Dockerfile consent")
	}
	if err := h.buildExecutor.Fence(ctx, job); !errors.Is(err, sandbox.ErrFunctionBuildFence) || api.reads != 1 {
		t.Fatal("Dockerfile starts must wait for requalification", err)
	}
}
