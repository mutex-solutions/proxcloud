package project

import (
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
)

// Install the observer even when starts are disabled: the next sync must still
// be able to stop, bill and clean an existing exact-UID attempt.
func (h *Handler) ConfigureManagedFunctionBuildExecutor(enabled bool) {
	limit := 0
	if enabled {
		limit = 1 // at each location
	}
	h.SetFunctionBuildExecutor(managedFunctionExecutor{h}, limit)
}

type managedFunctionExecutor struct{ h *Handler }

// Read-only projection of the site's settings and the evidence recorded by Apply.
type buildInstallation struct {
	ProvisionedBy, LastRunID, ServiceID string
	Spec                                struct {
		Network  struct{ Prefix string }
		Registry struct {
			Enabled       bool
			Host, Address string
		}
		Sandbox struct {
			Placement string
			Functions struct {
				Enabled bool
				Builds  platformlife.FunctionBuildSettings
			}
		}
	}
	Status struct {
		Phase     string
		TargetBOM *json.RawMessage
		BOM       struct{ SHA256 string }
		Providers struct{ Sandbox, Registry string }
		Sandbox   struct {
			Placement string
			Functions struct {
				TokenVersion string
				BuildProbe   *platformlife.FunctionBuildProbe
			}
		}
		Registry struct {
			Host, Address      string
			Applied, Sandboxes bool
		}
	}
}

func (in buildInstallation) enables(j FunctionBuildJob) bool {
	s := in.Spec.Sandbox
	return in.ProvisionedBy == "portal" && in.Status.Providers.Sandbox == j.ServiceID &&
		in.Status.Providers.Registry == j.RegistryID && s.Placement == "shared" &&
		in.Spec.Registry.Enabled && s.Functions.Enabled && s.Functions.Builds.Enabled &&
		(j.BuildMethod != sandbox.FunctionBuildpacksMethod || s.Functions.Builds.Buildpacks)
}

func (in buildInstallation) qualify(j FunctionBuildJob, host, sbGen, regGen, fwGen string) (sandbox.FunctionBuildSite, error) {
	s, st := in.Spec, in.Status
	p := st.Sandbox.Functions.BuildProbe
	if !in.enables(j) || in.LastRunID == "" || st.Phase != "ready" || st.TargetBOM != nil || st.BOM.SHA256 == "" ||
		st.Sandbox.Placement != "shared" || st.Sandbox.Functions.TokenVersion == "" ||
		!st.Registry.Applied || !st.Registry.Sandboxes || s.Registry.Host != host || st.Registry.Host != host ||
		st.Registry.Address != s.Registry.Address || !strings.HasPrefix(j.Destination, host+"/") ||
		sbGen == "" || regGen == "" || fwGen == "" || p == nil || p.FirewallGeneration != fwGen || p.RunID != in.LastRunID || p.BOMSHA != st.BOM.SHA256 ||
		p.SandboxGeneration != sbGen || p.RegistryGeneration != regGen || p.PlatformPrefix != s.Network.Prefix ||
		p.RegistryAddress != s.Registry.Address || !p.KubernetesAPIBlocked || !p.StoreBlocked || !p.PortalBlocked ||
		!p.NodeBlocked || !p.ControlPlaneBlocked || !p.FunctionBlocked || !p.SMTPBlocked || !p.PublicReachable || !p.RegistryUnauthorized {
		return sandbox.FunctionBuildSite{}, sandbox.ErrFunctionBuildFence
	}
	mirrors := s.Sandbox.Functions.Builds.RegistryMirrors
	if mirrors == nil {
		mirrors = []string{"mirror.gcr.io"}
	}
	site := sandbox.FunctionBuildSite{RegistryHost: host, RegistryAddress: p.RegistryAddress, PlatformPrefix: p.PlatformPrefix, FetchImage: p.FetchImage, Mirrors: mirrors}
	if j.BuildMethod == sandbox.FunctionBuildpacksMethod {
		bom, ok := platformlife.Lookup(st.BOM.SHA256)
		if !ok || bom.Images.BuildpacksBuilder == "" || bom.Images.BuildpacksRun == "" || p.FetchImage == "" || p.FetchImage != bom.Images.FunctionFetch {
			return sandbox.FunctionBuildSite{}, sandbox.ErrFunctionBuildFence
		}
		site.BuildpacksBuilder, site.BuildpacksRun = bom.Images.BuildpacksBuilder, bom.Images.BuildpacksRun
	}
	return site, nil
}

// functionBuildpacksOffered checks only stored site and provider state. The
// destination is a host prefix, not an attempt; dispatch checks live policy and capacity.
func (h *Handler) functionBuildpacksOffered(ctx context.Context, p *Project, serviceID string) bool {
	if p == nil || !p.IsEnabled() || !h.buildProjects[p.ID] || !p.HasService(serviceID) ||
		!h.fnScheduler || h.buildExecutor == nil || h.buildLimit <= 0 || h.fns == nil || h.functionFor == nil {
		return false
	}
	x := managedFunctionExecutor{h}
	j := FunctionBuildJob{ProjectID: p.ID, ServiceID: serviceID, BuildMethod: sandbox.FunctionBuildpacksMethod}
	sb, err := x.provider(ctx, j)
	if err != nil {
		return false
	}
	if _, off := sb.SandboxOffSince(); off {
		return false
	}
	fs, err := h.functionFor(sb)
	if err != nil || !h.functionsOffered(sb, fs) {
		return false
	}
	id, host, err := h.buildRegistry(ctx, &functionDoc{ServiceID: serviceID}, p)
	if err != nil {
		return false
	}
	j.RegistryID, j.Destination = id, host+"/"
	ss, _, err := x.offered(ctx, j, sb)
	return err == nil && ss != nil
}

func (x managedFunctionExecutor) provider(ctx context.Context, j FunctionBuildJob) (*externalservice.ExternalService, error) {
	if x.h.esSvc == nil || x.h.sandboxFor == nil {
		return nil, sandbox.ErrFunctionBuildFence
	}
	sb, err := x.h.esSvc.Get(ctx, j.ServiceID)
	if err != nil {
		return nil, err
	}
	if sb == nil || !sb.IsSandbox() || sb.ID != j.ServiceID || sb.OwningInstallation() == "" {
		return nil, sandbox.ErrFunctionBuildFence
	}
	return sb, nil
}

// Enabled reads only consent and identity. An unavailable DB is not an
// instruction to cancel a running pod. A changed binding or explicit opt-out is.
func (x managedFunctionExecutor) Enabled(ctx context.Context, j FunctionBuildJob) (bool, error) {
	if !x.h.buildProjects[j.ProjectID] {
		return false, nil
	}
	sb, err := x.provider(ctx, j)
	if err != nil {
		return false, err
	}
	if x.h.fns == nil {
		return false, sandbox.ErrFunctionBuildFence
	}
	var in buildInstallation
	found, err := x.h.fns.DB().C("platformInstallation").Get(ctx, sb.OwningInstallation(), &in)
	if err != nil {
		return false, err
	}
	reg, err := x.h.esSvc.Get(ctx, j.RegistryID)
	if err != nil {
		return false, err
	}
	return found && in.enables(j) && reg != nil && !reg.IsDisabled() && reg.IsRegistry() &&
		reg.OwningInstallation() == sb.OwningInstallation() && !sb.IsDisabled(), nil
}

// Observe and cleanup never require admission/credentials from the registry,
// a project membership, an enabled switch or a new capacity reservation.
func (x managedFunctionExecutor) observer(ctx context.Context, j FunctionBuildJob) (*sandbox.Service, error) {
	sb, err := x.provider(ctx, j)
	if err != nil {
		return nil, err
	}
	return x.h.sandboxFor(sb)
}
func (x managedFunctionExecutor) offered(ctx context.Context, j FunctionBuildJob, sb *externalservice.ExternalService) (*sandbox.Service, sandbox.FunctionBuildSite, error) {
	var v sandbox.FunctionBuildSite
	if x.h.buildLimit <= 0 || !x.h.buildProjects[j.ProjectID] || x.h.fns == nil || sb.IsDisabled() {
		return nil, v, sandbox.ErrFunctionBuildFence
	}
	reg, err := x.h.esSvc.Get(ctx, j.RegistryID)
	if err != nil {
		return nil, v, err
	}
	if reg == nil || !reg.IsRegistry() || reg.IsDisabled() || reg.OwningInstallation() != sb.OwningInstallation() {
		return nil, v, sandbox.ErrFunctionBuildFence
	}
	cfg, err := reg.RegistryConfig()
	if err != nil || !cfg.Functions {
		return nil, v, sandbox.ErrFunctionBuildFence
	}
	var in buildInstallation
	found, err := x.h.fns.DB().C("platformInstallation").Get(ctx, sb.OwningInstallation(), &in)
	if err != nil || !found {
		return nil, v, sandbox.ErrFunctionBuildFence
	}
	// The managed worker VM firewall is configured on the owning PVE provider.
	// Do not let evidence for an older group (or a legacy build bucket exception)
	// qualify a new start. This reads provider metadata, never its remote API.
	if in.ServiceID == "" || in.Status.Sandbox.Functions.BuildProbe == nil {
		return nil, v, sandbox.ErrFunctionBuildFence
	}
	pve, err := x.h.esSvc.Get(ctx, in.ServiceID)
	if err != nil || pve == nil || !pve.IsProxmox() || pve.IsDisabled() || pve.ObservationGeneration == "" {
		return nil, v, sandbox.ErrFunctionBuildFence
	}
	fw, ok := pve.PVESandboxConfig()
	if !ok || fw.Mode != "shared" || fw.Owner != sb.OwningInstallation() || !slices.Contains(fw.Deny, in.Spec.Network.Prefix) || fw.BuildStorage.Address != "" || fw.Registry.Address != in.Spec.Registry.Address || fw.Registry.Port != 443 {
		return nil, v, sandbox.ErrFunctionBuildFence
	}
	v, err = in.qualify(j, cfg.Host, sb.ObservationGeneration, reg.ObservationGeneration, pve.FunctionBuildFirewallGeneration())
	if err != nil {
		return nil, v, err
	}
	ss, err := x.h.sandboxFor(sb)
	return ss, v, err
}
func (x managedFunctionExecutor) Fence(ctx context.Context, j FunctionBuildJob) error {
	sb, err := x.provider(ctx, j)
	if err != nil {
		return err
	}
	ss, v, err := x.offered(ctx, j, sb)
	if err != nil {
		return err
	}
	if err = ss.FunctionBuildFence(ctx, v); err != nil {
		return err
	}
	return ss.CheckBuildCapacity(ctx)
}
func (x managedFunctionExecutor) Start(ctx context.Context, j FunctionBuildJob, archive string, push []byte) (uid string, err error) {
	sb, err := x.provider(ctx, j)
	if err != nil {
		return "", err
	}
	site := sb.OwningInstallation()
	if x.h.fns == nil {
		return "", sandbox.ErrFunctionBuildFence
	}
	db := x.h.fns.DB()
	err = db.WithTx(ctx, func(tc context.Context) error {
		if err := db.LockXact(tc, "platform-run:"+site); err != nil {
			return err
		}
		sb, err := x.provider(tc, j)
		if err != nil || sb.OwningInstallation() != site {
			return sandbox.ErrFunctionBuildFence
		}
		ss, v, err := x.offered(tc, j, sb)
		if err != nil {
			return err
		}
		uid, err = ss.StartFunctionBuild(tc, v, j, archive, push)
		return err
	})
	return uid, err
}
func (x managedFunctionExecutor) Observe(ctx context.Context, j FunctionBuildJob) (FunctionBuildObservation, error) {
	ss, err := x.observer(ctx, j)
	if err != nil {
		return FunctionBuildObservation{}, err
	}
	return ss.ObserveFunctionBuild(ctx, j)
}
func (x managedFunctionExecutor) Stop(ctx context.Context, j FunctionBuildJob) error {
	ss, err := x.observer(ctx, j)
	if err != nil {
		return err
	}
	return ss.StopFunctionBuild(ctx, j)
}
func (x managedFunctionExecutor) Logs(ctx context.Context, j FunctionBuildJob) ([]sandbox.BuildLogStage, error) {
	ss, err := x.observer(ctx, j)
	if err != nil {
		return nil, err
	}
	return ss.FunctionBuildLogs(ctx, j)
}
func (x managedFunctionExecutor) Cleanup(ctx context.Context, j FunctionBuildJob) error {
	ss, err := x.observer(ctx, j)
	if err != nil {
		return err
	}
	return ss.CleanupFunctionBuild(ctx, j)
}
