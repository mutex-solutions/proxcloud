package platformlife

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// Imports and RUN share infrastructure, never consent. Omission preserves each switch.
type SandboxTemplateSpec struct {
	Imports *SandboxTemplateSwitch `json:"imports,omitempty"`
	Builds  *SandboxTemplateSwitch `json:"builds,omitempty"`
}

type SandboxTemplateSwitch struct {
	Enabled *bool `json:"enabled,omitempty"`
}

type SandboxImportStatus struct {
	Worker      string `json:"worker"`
	Address     string `json:"address"`
	Ready       bool   `json:"ready"`
	BuildsReady bool   `json:"buildsReady,omitempty"`
}

func (s Spec) SandboxImports() bool {
	if s.Sandbox == nil || s.Sandbox.Templates == nil || s.Sandbox.Templates.Imports == nil {
		return false
	}
	enabled := s.Sandbox.Templates.Imports.Enabled
	return enabled != nil && *enabled
}

func (s Spec) SandboxBuilds() bool {
	if s.Sandbox == nil || s.Sandbox.Templates == nil {
		return false
	}
	v := s.Sandbox.Templates.Builds
	return v != nil && v.Enabled != nil && *v.Enabled
}

// Keep the import-only responses until the operator sets the RUN switch.
func (s Spec) sandboxTemplateText(importOnly, withBuilds string) string {
	if s.Sandbox == nil || s.Sandbox.Templates == nil || s.Sandbox.Templates.Builds == nil || s.Sandbox.Templates.Builds.Enabled == nil {
		return importOnly
	}
	return withBuilds
}

func (s Spec) SandboxWorkers() bool { return s.SandboxImports() || s.SandboxBuilds() }

func (in *Installation) importStatus() *SandboxImportStatus {
	if in.Status.Sandbox == nil {
		return nil
	}
	return in.Status.Sandbox.Imports
}

// A later opt-in must pass Apply even if the old pull binding is still usable.
func (in *Installation) ResetSandboxImportReadiness() {
	if v := in.importStatus(); v != nil && (v.Ready || v.BuildsReady) {
		next, imports := *in.Status.Sandbox, *v
		imports.Ready, imports.BuildsReady = false, false
		next.Imports = &imports
		in.Status.Sandbox = &next
	}
}

func (in *Installation) sandboxImportProblem(b *BOM) string {
	if !in.Spec.SandboxWorkers() && (in.importStatus() == nil || in.Spec.sandboxMode() == "") {
		return ""
	}
	actions := in.Spec.sandboxTemplateText("Template imports", "Template imports and builds")
	if in.Spec.sandboxMode() != SandboxShared {
		return actions + " require shared sandbox placement; existing separate platforms are not migrated."
	}
	if !in.Spec.Registry.enabled() || b.Feature(FeatureRegistry) == nil {
		return actions + " require the managed project registry on this installation."
	}
	c := b.Feature(FeatureSandbox)
	if c == nil {
		return "The installed BOM has no sandbox chart."
	}
	if !versionAtLeast(c.Chart.Version, "0.3.0") {
		return actions + " require sandbox chart 0.3.0 or newer."
	}
	if !validWorkerImage(b.Images.SandboxImport, "proxcloud-sandbox-import") {
		return "The installed BOM does not pin a published sandbox import worker by digest."
	}
	a, err := netip.ParseAddr(in.Spec.Registry.Address)
	if err != nil || !a.Is4() || !a.IsGlobalUnicast() || a.As4()[0] == 0 {
		return actions + " require one unicast registry IPv4 address."
	}
	return ""
}

const manualRegistryRefusal = "Managed imports cannot replace the sandbox provider's manually set config.sandbox.templateRegistry."

func (s Spec) manualRegistryRefusal() string {
	return s.sandboxTemplateText(manualRegistryRefusal, "Managed templates cannot replace the sandbox provider's manually set config.sandbox.templateRegistry.")
}

func manualTemplateRegistry(cfg map[string]any) bool {
	return str(cfg, "sandbox", "templateRegistry") != "" && str(cfg, "sandbox", "templateRegistryId") == ""
}

func (x *acq) prepareSandboxImports(ctx context.Context) error {
	if why := x.in.sandboxImportProblem(x.full); why != "" {
		return permanent(CodeSandboxRefused, "%s", why)
	}
	if !x.in.Spec.SandboxWorkers() && x.in.importStatus() == nil {
		return nil
	}
	if id := sandboxProviderID(x.in); x.in.Spec.SandboxWorkers() && id != "" {
		sb, err := x.r.Provider(ctx, id)
		if err != nil {
			return err
		}
		if sb != nil && manualTemplateRegistry(sb.Config) {
			return permanent(CodeSandboxRefused, "%s", x.in.Spec.manualRegistryRefusal())
		}
	}
	next := SandboxImportStatus{Worker: x.full.Images.SandboxImport, Address: x.in.Spec.Registry.Address}
	if st := x.in.importStatus(); st != nil {
		// Keep proven import admission while Apply checks RUN capacity again.
		next.Ready = st.Ready && x.in.Spec.SandboxImports() && st.Worker == next.Worker && st.Address == next.Address
		if *st == next {
			return nil
		}
	}
	return x.record(ctx, func(_ *Run, in *Installation, _ *Secrets) { in.Status.Sandbox.Imports = &next })
}

// Use the portal identity for the probe, not the workload admin. One gVisor
// pod proves the worker can run and the registry answers on the same fenced
// node. A fresh run uses fresh evidence.
func (x *acq) probeSandboxImport(ctx context.Context, wl *kamajik8s.Client, portal string, buildsReady bool) error {
	st := x.in.importStatus()
	policy, err := wl.GetCR(ctx, "cilium.io", "v2", "ciliumnetworkpolicies", sandbox.BuildNamespace, "build-egress")
	if err != nil || !importRegistryEgress(policy, st.Address) {
		return fmt.Errorf("the sandbox build egress policy does not open the registry IPv4 address on TCP 443")
	}
	if buildsReady && !sandbox.BuildEgressReady(policy, x.in.Spec.Network.Prefix, st.Address) {
		return fmt.Errorf("the sandbox build egress policy does not exclude the platform networks")
	}
	api, err := kamajik8s.New(portal)
	if err != nil {
		return err
	}
	setting, err := api.GetSecretData(ctx, sandbox.PrepullNamespace, "sandbox-import-worker")
	if err != nil || string(setting["image"]) != st.Worker {
		return fmt.Errorf("the sandbox import worker setting does not match the installed BOM")
	}
	base, err := sandboxPin("base")
	if err != nil {
		return err
	}
	name := "import-check-" + x.run.ID
	const probeLabel = "proxcloud.io/import-readiness"
	// A cancelled run may leave a terminal probe. Never delete a worker or
	// the live probe of this run; use the observed UID even for the old check.
	if old, err := api.ListPods(ctx, sandbox.BuildNamespace, probeLabel+"=true"); err == nil {
		for _, p := range old {
			oldName, uid, phase := str(p, "metadata", "name"), str(p, "metadata", "uid"), str(p, "status", "phase")
			if oldName != name && strings.HasPrefix(oldName, "import-check-") && uid != "" && (phase == "Succeeded" || phase == "Failed") {
				_ = api.DeleteCoreUID(ctx, "pods", sandbox.BuildNamespace, oldName, uid)
			}
		}
	}
	var pod map[string]any
	if pod, err = api.GetCore(ctx, "pods", sandbox.BuildNamespace, name); err != nil {
		return err
	}
	if pod == nil {
		pod = object("v1", "Pod", sandbox.BuildNamespace, name)
		pod["metadata"].(map[string]any)["labels"] = map[string]any{sandbox.LabelImport: "true", probeLabel: "true"}
		host := x.in.Spec.Registry.Host
		resources := map[string]any{"requests": map[string]any{"cpu": "100m", "memory": "128Mi", "ephemeral-storage": "16Mi"}, "limits": map[string]any{"ephemeral-storage": "16Mi"}}
		security := map[string]any{"runAsUser": 65532, "runAsNonRoot": true, "readOnlyRootFilesystem": true, "allowPrivilegeEscalation": false, "capabilities": map[string]any{"drop": []any{"ALL"}}}
		pod["spec"] = map[string]any{
			"runtimeClassName": sandbox.Config{}.WithDefaults().RuntimeClass, "automountServiceAccountToken": false, "enableServiceLinks": false,
			"nodeSelector":  sandbox.BuildNodeSelector(),
			"restartPolicy": "Never", "priorityClassName": "proxcloud-build", "activeDeadlineSeconds": int64(90),
			"containers": []any{map[string]any{
				"name": "check", "image": base, "imagePullPolicy": "Always", "command": []any{"/bin/sh", "-ec"},
				"args":      []any{`test "$(curl -sS --max-time 10 -o /dev/null -w '%{http_code} %{remote_ip} %header{www-authenticate}' "https://$1/v2/")" = "401 $2 Bearer realm=\"https://$1/token\",service=\"$1\"" && test "$(curl -sS --max-time 10 -u check:invalid -o /dev/null -w '%{http_code} %{remote_ip}' "https://$1/token?service=$1")" = "401 $2"`, "check", host, st.Address},
				"resources": resources, "securityContext": security,
			}, map[string]any{
				// The worker is distroless. With no arguments it exits before touching any registry.
				"name": "worker", "image": st.Worker, "imagePullPolicy": "Always", "command": []any{"/sandbox-import"},
				"resources": resources, "securityContext": security, "terminationMessagePolicy": "FallbackToLogsOnError",
			}},
		}
		if err := api.CreateCore(ctx, "pods", pod); err != nil {
			return err
		}
		return fmt.Errorf("waiting for the sandbox node registry challenge")
	}
	var registryOK, workerRan bool
	statuses, _ := dig(pod, "status", "containerStatuses").([]any)
	for _, status := range statuses {
		exit := numberOr(dig(status, "state", "terminated", "exitCode"), -1)
		switch dig(status, "name") {
		case "check":
			registryOK = exit == 0
		case "worker":
			message, _ := dig(status, "state", "terminated", "message").(string)
			workerRan = exit == 1 && strings.TrimSpace(message) == "expected project, immutable source, destination and operator policy"
		}
	}
	switch str(pod, "status", "phase") {
	case "Succeeded", "Failed":
		containers, _ := dig(pod, "spec", "containers").([]any)
		if registryOK && workerRan && slices.ContainsFunc(containers, func(c any) bool {
			return dig(c, "name") == "worker" && dig(c, "image") == st.Worker
		}) {
			return nil
		}
		if uid := str(pod, "metadata", "uid"); uid != "" {
			_ = api.DeleteCoreUID(ctx, "pods", sandbox.BuildNamespace, name, uid)
		}
		return fmt.Errorf("the sandbox node did not verify both the pinned import worker and the registry DNS and TLS challenge")
	}
	return fmt.Errorf("waiting for a secured sandbox node to run the pinned import worker and the registry challenge")
}

func importRegistryEgress(policy map[string]any, address string) bool {
	specs, _ := policy["specs"].([]any)
	for _, spec := range specs {
		egress, _ := dig(spec, "egress").([]any)
		for _, rule := range egress {
			cidrs, _ := dig(rule, "toCIDR").([]any)
			ports, _ := dig(rule, "toPorts").([]any)
			if len(cidrs) != 1 || cidrs[0] != address+"/32" {
				continue
			}
			for _, p := range ports {
				rules, _ := dig(p, "ports").([]any)
				if slices.ContainsFunc(rules, func(port any) bool { return dig(port, "port") == "443" && dig(port, "protocol") == "TCP" }) {
					return true
				}
			}
		}
	}
	return false
}

// Publish the pair only after registration and the live checks. The project
// path consults the installation's Ready bit, never a provider form alone.
func (x *acq) registerSandboxImports(ctx context.Context, wl *kamajik8s.Client) error {
	if !x.in.Spec.SandboxWorkers() {
		return nil
	}
	st, ids := x.in.importStatus(), x.in.Status.Providers
	if st == nil || ids == nil || ids.Registry == "" || ids.Sandbox == "" {
		return waiting(CodeComponentUnhealthy, "The sandbox and registry providers are not both registered yet.")
	}
	if _, err := probeRegistry(ctx, x.in.Spec.Registry.Host, st.Address); err != nil {
		return waiting(CodeComponentUnhealthy, "The template registry has not passed its TLS and login checks.")
	}
	portal, _, err := x.sandboxKubeconfigs(ctx, wl)
	if err != nil {
		return err
	}
	var buildWait error
	if x.in.Spec.SandboxBuilds() {
		if _, err := checkBuildCapacity(ctx, wl); err != nil {
			buildWait = waiting(CodeComponentUnhealthy, "Sandbox build capacity: %s", clip(err.Error()))
			if !x.in.Spec.SandboxImports() {
				return buildWait
			}
		}
	}
	buildsReady := x.in.Spec.SandboxBuilds() && buildWait == nil
	if buildsReady {
		// A separate quota leaves the pinned chart's objects under Helm ownership.
		quota := object("v1", "ResourceQuota", sandbox.BuildNamespace, "template-disk")
		quota["spec"] = map[string]any{"hard": map[string]any{"requests.ephemeral-storage": "10Gi", "limits.ephemeral-storage": "10Gi"}}
		if err := wl.ApplyResourceQuota(ctx, quota); err != nil {
			return err
		}
	}
	if err := x.probeSandboxImport(ctx, wl, portal, buildsReady); err != nil {
		return waiting(CodeComponentUnhealthy, "Sandbox %s readiness: %s", x.in.Spec.sandboxTemplateText("import", "template"), clip(err.Error()))
	}
	sb, err := SandboxProviderBody(x.renderInput(), x.in.ServiceID, portal)
	if err != nil {
		return err
	}
	cfg := sb["config"].(map[string]any)["sandbox"].(map[string]any)
	cfg["templateRegistry"], cfg["templateRegistryId"], cfg["importWorkerImage"] = x.in.Spec.Registry.Host+"/t", ids.Registry, st.Worker
	reg := RegistryProviderBody(x.renderInput(), x.sec.Registry, x.in.Status.Registry.Sandboxes && x.in.Spec.functions() != nil)
	reg["config"].(map[string]any)["registry"].(map[string]any)["templateSandboxId"] = ids.Sandbox
	if err := x.publishSandboxImportPair(ctx, ids, reg, sb, buildsReady); err != nil {
		return err
	}
	if buildWait != nil {
		return buildWait // keep the live probe result for the next pass of this run
	}
	if api, err := kamajik8s.New(portal); err == nil {
		name := "import-check-" + x.run.ID
		if pod, err := api.GetCore(ctx, "pods", sandbox.BuildNamespace, name); err == nil {
			if uid := str(pod, "metadata", "uid"); uid != "" {
				_ = api.DeleteCoreUID(ctx, "pods", sandbox.BuildNamespace, name, uid)
			}
		}
	}
	actions := x.in.Spec.sandboxTemplateText("Digest imports", "Requested template actions")
	return x.note(ctx, StageItem{ID: "sandbox-imports", State: "done", Message: actions + " are ready for projects with both providers attached."})
}

func (x *acq) publishSandboxImportPair(ctx context.Context, ids *ProviderIDs, reg, sb map[string]any, buildsReady bool) error {
	for _, pair := range []struct {
		id   string
		body map[string]any
	}{{ids.Registry, reg}, {ids.Sandbox, sb}} {
		if err := x.check(ctx); err != nil {
			return err
		}
		id, err := x.r.Register(ctx, pair.body)
		if err != nil {
			return err
		}
		if id != pair.id {
			return permanent(CodeProviderConflict, "The sandbox template registry provider pair changed during registration.")
		}
	}
	// Adoption preserves operator status, so the desired bodies are not enough.
	why := x.in.SandboxImportPairProblem(ctx, x.r.Provider)
	if err := x.record(ctx, func(_ *Run, in *Installation, _ *Secrets) {
		in.Status.Sandbox.Imports.Ready = why == "" && in.Spec.SandboxImports()
		in.Status.Sandbox.Imports.BuildsReady = why == "" && buildsReady && in.Spec.SandboxBuilds()
	}); err != nil {
		return err
	}
	if why != "" {
		return waiting(CodeComponentUnhealthy, "%s", why)
	}
	return nil
}

// SandboxImportPairProblem checks the current providers without changing their
// status, pull binding or the stored record of a successful probe.
func (in *Installation) SandboxImportPairProblem(ctx context.Context, provider func(context.Context, string) (*externalservice.ExternalService, error)) string {
	st, ids := in.importStatus(), in.Status.Providers
	if ids == nil || ids.Sandbox == "" {
		return "The sandbox and registry providers are not both registered for " + in.Spec.sandboxTemplateText("imports.", "template work.")
	}
	if provider == nil {
		return "The sandbox and registry provider pair could not be read."
	}
	sb, err := provider(ctx, ids.Sandbox)
	if err != nil || sb == nil || !sb.IsSandbox() || sb.OwningInstallation() != in.ID {
		return "The sandbox provider could not be confirmed for this installation."
	}
	if manualTemplateRegistry(sb.Config) {
		return in.Spec.manualRegistryRefusal()
	}
	if why := sb.SandboxImportProblem(); why != "" {
		return why
	}
	if ids.Registry == "" || !in.Spec.Registry.enabled() {
		return in.Spec.sandboxTemplateText("Template imports", "Template imports and builds") + " require a registered project registry."
	}
	reg, err := provider(ctx, ids.Registry)
	if err != nil || reg == nil || !reg.IsRegistry() || reg.OwningInstallation() != in.ID {
		return "The project registry provider could not be confirmed for this installation."
	}
	if reg.IsDisabled() {
		return "The project registry provider is disabled; enable it under Cloud providers to admit sandbox " + in.Spec.sandboxTemplateText("imports.", "template work.")
	}
	if st == nil {
		return "Apply must prepare the sandbox import worker and registry binding."
	}
	if str(reg.Config, "registry", "host") != in.Spec.Registry.Host || str(reg.Config, "registry", "templateSandboxId") != ids.Sandbox ||
		str(sb.Config, "sandbox", "templateRegistryId") != ids.Registry || str(sb.Config, "sandbox", "templateRegistry") != in.Spec.Registry.Host+"/t" ||
		str(sb.Config, "sandbox", "importWorkerImage") != st.Worker {
		return "The sandbox provider is not bound to the expected project registry and pinned worker."
	}
	return ""
}

func checkBuildCapacity(ctx context.Context, wl *kamajik8s.Client) ([]map[string]any, error) {
	nodes, err := wl.ListNodes(ctx)
	if err != nil {
		return nil, err
	}
	pods, err := wl.ListPodsAllNamespaces(ctx, "")
	if err != nil {
		return nil, err
	}
	return nodes, sandbox.ManagedBuildCapacity(nodes, pods)
}

func (in *Installation) sandboxWorkersPending(nodes []map[string]any) bool {
	if in.Spec.sandboxMode() == "" {
		return false
	}
	// Stage cluster records the requested count before the machines exist.
	sb := in.Spec.Sandbox
	remaining := sb.Autoscale.floor(sb.Count)
	for _, node := range nodes {
		if securedSandboxNodeReady(node) {
			remaining--
		}
	}
	return remaining > 0
}

func (in *Installation) sandboxImportCheck(ctx context.Context, wl *kamajik8s.Client, provider func(context.Context, string) (*externalservice.ExternalService, error)) *Check {
	st := in.importStatus()
	row := &Check{ID: "sandbox-imports", Status: CheckWarn}
	if !in.Spec.SandboxWorkers() {
		if st == nil {
			return nil
		}
		row.Status, row.Message = CheckOK, in.Spec.sandboxTemplateText("Imports", "Imports and builds")+" are off; installed infrastructure and existing image pulls are retained."
		return row
	}
	if in.Spec.SandboxBuilds() && wl == nil {
		row.Message = "RUN builds requested. Apply must confirm the capacity of a secured sandbox node."
		return row
	}
	if in.Spec.SandboxBuilds() {
		if nodes, err := checkBuildCapacity(ctx, wl); err != nil {
			row.Message = "RUN builds need a secured sandbox node with 1 free CPU, 2 GiB memory and 10 GiB disk."
			switch {
			case in.Spec.SandboxImports():
				row.Message += " Apply can still prepare digest imports."
			case errors.Is(err, sandbox.ErrNoCapacity) && in.sandboxWorkersPending(nodes):
				row.Message += " Some requested workers are not ready and secured yet. Apply rechecks capacity before enabling RUN builds."
			default:
				row.Status = CheckFail
			}
			return row
		}
	}
	if why := in.SandboxImportPairProblem(ctx, provider); why != "" {
		row.Message = why
		if why == in.Spec.manualRegistryRefusal() {
			row.Status = CheckFail
		}
		return row
	}
	if wl != nil && !in.Spec.SandboxBuilds() {
		nodes, err := wl.ListNodes(ctx)
		if err != nil || !slices.ContainsFunc(nodes, func(node map[string]any) bool {
			return dig(node, "spec", "unschedulable") != true && securedSandboxNodeReady(node)
		}) {
			row.Message = "No ready, fenced sandbox worker could be confirmed; Apply will not admit imports without one."
			return row
		}
	}
	if (!in.Spec.SandboxImports() || st.Ready) && (!in.Spec.SandboxBuilds() || st.BuildsReady) {
		row.Status, row.Message = CheckOK, in.Spec.sandboxTemplateText("Imports requested, prepared and ready.", "Requested template actions are prepared and ready.")
	} else {
		row.Message = in.Spec.sandboxTemplateText("Imports", "Template actions") + " requested and prepared; awaiting node capacity and registry checks in Apply."
	}
	return row
}

func securedSandboxNodeReady(node map[string]any) bool {
	if str(node, "metadata", "labels", GroupLabel) != SandboxGroup || condition(node, "Ready") != "True" {
		return false
	}
	taints, _ := dig(node, "spec", "taints").([]any)
	return !slices.ContainsFunc(taints, func(t any) bool { return dig(t, "key") == UnsecuredTaintKey })
}

func (in *Installation) sandboxImportChanges(b *BOM) []PlanChange {
	if in.importStatus() == nil && !in.Spec.SandboxWorkers() {
		return nil
	}
	actions := in.Spec.sandboxTemplateText("imports", "imports and builds")
	row := PlanChange{Cluster: ClusterName, Name: "sandbox-imports", Class: ClassChart, Stage: stageRegister, To: "off", Impact: "Close new " + actions + ". Keep prepared infrastructure and image pulls."}
	if why := in.sandboxImportProblem(b); why != "" {
		row.Class, row.Blocking = ClassRefused, why
	} else if in.Spec.SandboxWorkers() {
		row.To = "ready"
		row.Impact = "Verify sbx-build, scoped RBAC, gVisor placement and the registry at " + in.Spec.Registry.Address + ":443. Publish admission after both providers are registered."
	}
	if in.Spec.SandboxBuilds() {
		row.Impact += " Allow one RUN build per installation. Customer commands can run as root inside gVisor on shared sandbox nodes. Reserve 1 CPU, 2 GiB memory and 10 GiB disk."
	}
	return []PlanChange{row}
}
