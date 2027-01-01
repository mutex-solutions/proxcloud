package platformlife

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/kamajik8s"
	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/functionarchive"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

const functionBuildTrust = "On this platform a build always runs on a machine of the platform cluster. gVisor is the one wall between a customer's Dockerfile and that machine."

type FunctionBuildSettings struct {
	Enabled               bool     `json:"enabled"`
	Buildpacks            bool     `json:"buildpacks,omitempty"`
	AcknowledgeSharedNode bool     `json:"acknowledgeSharedNode"`
	RegistryMirrors       []string `json:"registryMirrors"` // nil = default; [] disables
}

// Process-owner inventory only; neither tenant requests nor the installation
// API (including an operator's PUT) can select destinations for the runner.
type FunctionBuildCanaryInventory map[string]functionarchive.CanarySet

var fixtureSiteID = regexp.MustCompile(`^pi-[a-f0-9]{8}$`)

func ParseFunctionBuildCanaries(raw string) (FunctionBuildCanaryInventory, error) {
	if raw == "" {
		return nil, nil
	}
	bad := errors.New("invalid fixed function-build canary inventory")
	if len(raw) > 65536 {
		return nil, bad
	}
	var sites FunctionBuildCanaryInventory
	d := json.NewDecoder(strings.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(&sites) != nil || d.Decode(&struct{}{}) != io.EOF || len(sites) == 0 || len(sites) > 64 {
		return nil, bad
	}
	for id, v := range sites {
		if !fixtureSiteID.MatchString(id) || v.Validate() != nil {
			return nil, bad
		}
	}
	return sites, nil
}

type FunctionBuildProbe struct {
	RunID                string `json:"runId"`
	BOMSHA               string `json:"bomSHA"`
	SandboxGeneration    string `json:"sandboxGeneration"`
	RegistryGeneration   string `json:"registryGeneration"`
	FirewallGeneration   string `json:"firewallGeneration"`
	PlatformPrefix       string `json:"platformPrefix"`
	RegistryAddress      string `json:"registryAddress"`
	FetchImage           string `json:"fetchImage"`
	KubernetesAPIBlocked bool   `json:"kubernetesAPIBlocked"`
	StoreBlocked         bool   `json:"storeBlocked"`
	PortalBlocked        bool   `json:"portalBlocked"`
	NodeBlocked          bool   `json:"nodeBlocked"`
	ControlPlaneBlocked  bool   `json:"controlPlaneBlocked"`
	FunctionBlocked      bool   `json:"functionBlocked"`
	SMTPBlocked          bool   `json:"smtpBlocked"`
	PublicReachable      bool   `json:"publicReachable"`
	RegistryUnauthorized bool   `json:"registryUnauthorized"`
}

func (s Spec) FunctionBuilds() bool {
	return s.Sandbox != nil && s.Sandbox.Functions != nil && s.Sandbox.Functions.Builds != nil && s.Sandbox.Functions.Builds.Enabled
}
func (in *Installation) resetFunctionProbe() {
	if sb := in.Status.Sandbox; sb != nil && sb.Functions != nil && sb.Functions.BuildProbe != nil {
		copy, f := *sb, *sb.Functions
		f.BuildProbe = nil
		copy.Functions = &f
		in.Status.Sandbox = &copy
	}
}

var functionMirror = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$`)

func (in *Installation) functionBuildProblem(b *BOM) string {
	if !in.Spec.FunctionBuilds() {
		return ""
	}
	fn := in.Spec.Sandbox.Functions
	v := fn.Builds
	if in.ProvisionedBy != "portal" || in.Spec.sandboxMode() != SandboxShared || !fn.Enabled || !in.Spec.Registry.enabled() {
		return "Function builds require managed shared placement, functions and the project registry."
	}
	if !v.AcknowledgeSharedNode {
		return functionBuildTrust + " Explicitly acknowledge this risk before activating the site."
	}
	if len(v.RegistryMirrors) > 4 {
		return "At most four registry mirrors are supported."
	}
	for _, m := range v.RegistryMirrors {
		if len(m) > 253 || !functionMirror.MatchString(m) {
			return "Registry mirrors must be DNS names without credentials, paths or schemes."
		}
	}
	if b == nil || b.Feature(FeatureSandbox) == nil || !versionAtLeast(b.Feature(FeatureSandbox).Chart.Version, "0.3.1") || !validWorkerImage(b.Images.FunctionFetch, "proxcloud-function-fetch") {
		return "Function builds require sandbox chart 0.3.1 or newer and a published fetch helper pinned in the installed BOM."
	}
	if v.Buildpacks && (b.Images.BuildpacksBuilder == "" || b.Images.BuildpacksRun == "") {
		return "Buildpacks requires both the builder and run images pinned in the platform BOM. Upgrade the platform before enabling Buildpacks."
	}
	return ""
}
func probeHash(v any) string {
	b, _ := json.Marshal(v)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}
func (in *Installation) functionBuildChange(b *BOM) []PlanChange {
	if !in.Spec.FunctionBuilds() {
		return nil
	}
	return []PlanChange{{Cluster: ClusterName, Name: "function-build-isolation", Class: ClassChart, Stage: stageRegister, To: "qualify", Impact: functionBuildTrust + " Certify the nine network controls for this run before admitting work.", Blocking: in.functionBuildProblem(b)}}
}

// Read the same registered generations that dispatch will consume. Never use
// a rendered provider body: adoption can preserve disabled status and secrets.
func (x *acq) probeIdentity(ctx context.Context) (FunctionBuildProbe, sandbox.Config, error) {
	st := x.in.Status
	ids := st.Providers
	var r FunctionBuildProbe
	var cfg sandbox.Config
	closed := errors.New("registered provider binding unavailable for function builds")
	if x.r.Provider == nil || ids == nil || st.Registry == nil || !st.Registry.Applied || !st.Registry.Sandboxes || st.Registry.Address != x.in.Spec.Registry.Address || st.Registry.Host != x.in.Spec.Registry.Host || x.run.BOM.SHA256 == "" {
		return r, cfg, closed
	}
	sb, e := x.r.Provider(ctx, ids.Sandbox)
	if e != nil || sb == nil || !sb.IsSandbox() || sb.OwningInstallation() != x.in.ID || sb.IsDisabled() || sb.ObservationGeneration == "" {
		return r, cfg, closed
	}
	reg, e := x.r.Provider(ctx, ids.Registry)
	if e != nil || reg == nil || !reg.IsRegistry() || reg.OwningInstallation() != x.in.ID || reg.IsDisabled() || reg.ObservationGeneration == "" {
		return r, cfg, closed
	}
	pve, e := x.r.Provider(ctx, x.in.ServiceID)
	if e != nil || pve == nil || !pve.IsProxmox() || pve.IsDisabled() || pve.ObservationGeneration == "" {
		return r, cfg, closed
	}
	fw, ok := pve.PVESandboxConfig()
	if !ok || fw.Owner != x.in.ID || fw.Mode != "shared" || !slices.Contains(fw.Deny, x.in.Spec.Network.Prefix) || fw.BuildStorage.Address != "" || fw.Registry.Address != st.Registry.Address || fw.Registry.Port != 443 {
		return r, cfg, closed
	}
	cfg = sb.SandboxConfig().WithDefaults()
	if !cfg.Shared || cfg.RuntimeClass != "gvisor" || !cfg.Functions.Enabled {
		return r, cfg, closed
	}
	rc, e := reg.RegistryConfig()
	if e != nil || !rc.Functions || rc.Host != st.Registry.Host {
		return r, cfg, closed
	}
	r = FunctionBuildProbe{RunID: x.run.ID, BOMSHA: x.run.BOM.SHA256, SandboxGeneration: sb.ObservationGeneration, RegistryGeneration: reg.ObservationGeneration, FirewallGeneration: firewallProbeGeneration(pve), PlatformPrefix: x.in.Spec.Network.Prefix, RegistryAddress: st.Registry.Address, FetchImage: x.full.Images.FunctionFetch}
	return r, cfg, nil
}
func firewallProbeGeneration(p *externalservice.ExternalService) string {
	return probeHash([]any{p.ID, p.Type, p.Status, p.Config, p.ObservationGeneration})
}

func functionProbeKey(installationID string, r FunctionBuildProbe, canaries functionarchive.CanarySet, host string) string {
	return probeHash([]any{installationID, r.RunID, r.BOMSHA, r.SandboxGeneration, r.RegistryGeneration, r.FirewallGeneration, r.PlatformPrefix, r.RegistryAddress, r.FetchImage, canaries, host})
}
func functionProbePod(name, key, image, host, address string, v functionarchive.CanarySet) map[string]any {
	type M = map[string]any
	data, _ := json.Marshal(v)
	budget := M{"cpu": "100m", "memory": "64Mi", "ephemeral-storage": "16Mi"}
	container := M{
		"name": "check", "image": image, "command": []any{"/function-fetch"},
		"args":            []any{"check-build-isolation", string(data), host, address, key},
		"securityContext": M{"runAsNonRoot": true, "runAsUser": 65532, "readOnlyRootFilesystem": true, "allowPrivilegeEscalation": false, "capabilities": M{"drop": []any{"ALL"}}},
		"resources":       M{"requests": budget, "limits": budget},
	}
	return M{"apiVersion": "v1", "kind": "Pod",
		"metadata": M{"name": name, "namespace": sandbox.BuildNamespace, "labels": M{"proxcloud.io/function-qualification": "true"}, "annotations": M{"proxcloud.io/qualification-key": key}},
		"spec": M{"runtimeClassName": "gvisor", "nodeSelector": sandbox.BuildNodeSelector(), "priorityClassName": "proxcloud-build",
			"automountServiceAccountToken": false, "enableServiceLinks": false, "restartPolicy": "Never", "activeDeadlineSeconds": int64(60),
			"containers": []any{container}},
	}
}
func functionProbeSucceeded(p map[string]any, uid, key string, expected map[string]any) bool {
	if uid == "" || str(p, "metadata", "uid") != uid || str(p, "metadata", "annotations", "proxcloud.io/qualification-key") != key || str(p, "spec", "runtimeClassName") != "gvisor" || str(p, "status", "phase") != "Succeeded" || dig(p, "spec", "automountServiceAccountToken") != false {
		return false
	}
	cs, _ := dig(p, "spec", "containers").([]any)
	s, _ := dig(p, "status", "containerStatuses").([]any)
	if len(cs) != 1 || len(s) != 1 || dig(p, "spec", "initContainers") != nil || dig(p, "spec", "volumes") != nil || dig(p, "spec", "ephemeralContainers") != nil {
		return false
	}
	for _, k := range []string{"hostNetwork", "hostPID", "hostIPC", "shareProcessNamespace"} {
		if v := dig(p, "spec", k); v != nil && v != false {
			return false
		}
	}
	if str(p, "metadata", "namespace") != sandbox.BuildNamespace || str(p, "metadata", "name") != str(expected, "metadata", "name") || str(p, "metadata", "labels", "proxcloud.io/function-qualification") != "true" || str(p, "spec", "priorityClassName") != "proxcloud-build" || dig(p, "spec", "enableServiceLinks") != false {
		return false
	}
	for k, v := range sandbox.BuildNodeSelector() {
		if dig(p, "spec", "nodeSelector", k) != v {
			return false
		}
	}
	for _, k := range []string{"env", "envFrom", "volumeMounts", "lifecycle"} {
		if dig(cs[0], k) != nil {
			return false
		}
	}
	want := dig(expected, "spec", "containers").([]any)[0]
	for _, k := range []string{"name", "command", "args", "image", "securityContext"} {
		a, e1 := json.Marshal(dig(cs[0], k))
		b, e2 := json.Marshal(dig(want, k))
		if e1 != nil || e2 != nil || !bytes.Equal(a, b) {
			return false
		}
	}
	return dig(s[0], "name") == "check" && numberOr(dig(s[0], "state", "terminated", "exitCode"), -1) == 0 && dig(s[0], "state", "terminated", "message") == "function-build-probe-v1:"+key
}
func (x *acq) registerFunctionBuildProbe(ctx context.Context) error {
	if !x.in.Spec.FunctionBuilds() {
		return nil
	}
	if why := x.in.functionBuildProblem(x.full); why != "" {
		return permanent(CodeSandboxRefused, "%s", why)
	}
	if x.in.Status.Sandbox == nil || x.in.Status.Sandbox.Functions == nil || x.in.Status.Sandbox.Functions.TokenVersion == "" {
		return waiting(CodeComponentUnhealthy, "Function registration incomplete.")
	}
	r, cfg, e := x.probeIdentity(ctx)
	if e != nil {
		return waiting(CodeComponentUnhealthy, "Function build provider binding is not current.")
	}
	// Use precisely the registered portal credential verified by probeIdentity.
	api, e := kamajik8s.New(cfg.Kubeconfig)
	if e != nil {
		return e
	}
	targets, ok := x.r.FunctionBuildCanaries[x.in.ID]
	if !ok || targets.Validate() != nil {
		return permanent(CodeIsolationNotEnforced, "No fixed qualification inventory approved for this installation.")
	}
	host := x.in.Spec.Registry.Host
	name := "function-check-" + x.run.ID
	key := functionProbeKey(x.in.ID, r, targets, host)
	sr := x.receipt()
	if proof := x.in.Status.Sandbox.Functions.BuildProbe; proof != nil && proof.RunID == x.run.ID && sr.FunctionProbeUID != "" {
		if sr.FunctionProbeKey != key || functionProbeKey(x.in.ID, *proof, targets, host) != key {
			return permanent(CodeIsolationNotEnforced, "Qualification binding changed while cleaning the probe.")
		}
		if e = api.DeleteCoreUID(ctx, "pods", sandbox.BuildNamespace, name, sr.FunctionProbeUID); e != nil {
			return waiting(CodeComponentUnhealthy, "Waiting for exact qualification pod cleanup.")
		}
		return nil
	}
	expected := functionProbePod(name, key, r.FetchImage, host, r.RegistryAddress, targets)
	site := sandbox.FunctionBuildSite{RegistryHost: host, RegistryAddress: r.RegistryAddress, PlatformPrefix: r.PlatformPrefix, FetchImage: r.FetchImage}
	ss := sandbox.NewWithAPI(api, cfg, x.in.Status.Providers.Sandbox)
	if sr.FunctionProbeUID == "" {
		if e = ss.FunctionBuildFence(ctx, site); e != nil {
			return waiting(CodeComponentUnhealthy, "Function build policy or admission check failed.")
		}
		if e = ss.CheckBuildCapacity(ctx); e != nil {
			return waiting(CodeComponentUnhealthy, "No qualified function build capacity.")
		}
		if e = targets.Reference(ctx); e != nil {
			return waiting(CodeComponentUnhealthy, "A fixed qualification listener did not answer the platform reference check.")
		}
		if e = x.check(ctx); e != nil {
			return e
		}
		uid, e := api.CreateCoreUID(ctx, "pods", expected)
		if e != nil || uid == "" {
			return waiting(CodeComponentUnhealthy, "Probe creation was not confirmed; never adopt a pod by name.")
		}
		if e = x.recordReceipt(ctx, func(sr *StageReceipt, _ *Installation, _ *Secrets) {
			sr.FunctionProbeUID = uid
			sr.FunctionProbeKey = key
		}); e != nil {
			return e
		}
		return waiting(CodeComponentUnhealthy, "Waiting for the current function build isolation probe.")
	}
	if sr.FunctionProbeKey != key {
		return permanent(CodeIsolationNotEnforced, "Function build configuration changed during qualification; start a new run.")
	}
	pod, e := api.GetCore(ctx, "pods", sandbox.BuildNamespace, name)
	if e != nil || str(pod, "metadata", "uid") != sr.FunctionProbeUID {
		return waiting(CodeComponentUnhealthy, "Exact qualification pod unavailable.")
	}
	phase := str(pod, "status", "phase")
	if phase != "Succeeded" && phase != "Failed" {
		return waiting(CodeComponentUnhealthy, "Waiting for function build isolation checks.")
	}
	if !functionProbeSucceeded(pod, sr.FunctionProbeUID, key, expected) {
		_ = api.DeleteCoreUID(ctx, "pods", sandbox.BuildNamespace, name, sr.FunctionProbeUID)
		return permanent(CodeIsolationNotEnforced, "Function build isolation controls did not pass.")
	}
	if targets.Reference(ctx) != nil || ss.FunctionBuildFence(ctx, site) != nil {
		return permanent(CodeIsolationNotEnforced, "Reference listeners or build fence changed during qualification.")
	}
	finished, _ := dig(dig(pod, "status", "containerStatuses").([]any)[0], "state", "terminated", "finishedAt").(string)
	stamp, err := time.Parse(time.RFC3339Nano, finished)
	if err != nil || time.Since(stamp) < 0 || time.Since(stamp) > 2*time.Minute {
		return permanent(CodeIsolationNotEnforced, "Qualification result expired; start a new run.")
	}
	// The pinned helper emitted its versioned marker only after all seven timed
	// denies and both positives succeeded. Missing or negative measurements never
	// become a partially valid receipt.
	r.KubernetesAPIBlocked, r.StoreBlocked, r.PortalBlocked, r.NodeBlocked, r.ControlPlaneBlocked, r.FunctionBlocked, r.SMTPBlocked = true, true, true, true, true, true, true
	r.RegistryUnauthorized, r.PublicReachable = true, true
	if e = x.save(ctx, func(_ *Run, in *Installation, _ *Secrets) {
		if in.Spec.FunctionBuilds() && in.LastRunID == r.RunID {
			in.Status.Sandbox.Functions.BuildProbe = &r
		}
	}); e != nil {
		return e
	}
	if e = api.DeleteCoreUID(ctx, "pods", sandbox.BuildNamespace, name, sr.FunctionProbeUID); e != nil {
		return waiting(CodeComponentUnhealthy, "Waiting for exact qualification pod cleanup.")
	}
	return nil
}
