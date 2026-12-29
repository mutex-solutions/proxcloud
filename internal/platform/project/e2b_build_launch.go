package project

import (
	"context"
	"net/http"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// reserveBuildLaunch serializes capacity using durable reservations. The caller
// observes Kubernetes before entering this short transaction; no cluster I/O or
// pin acquisition occurs while the project/name lock is held.
func (h *Handler) reserveBuildLaunch(ctx context.Context, c *e2bCaller, t *sandboxTemplateDoc, b *templateBuild, active map[string]bool) error {
	ctx, cancel := context.WithTimeout(ctx, templateMutationTimeout)
	defer cancel()
	return h.sbTemplates.DB().WithTx(ctx, func(tc context.Context) error {
		if err := h.sbTemplates.DB().LockXact(tc, projectTemplateLock(t.ProjectID)); err != nil {
			return err
		}
		if c.ss.Config().Import.Managed {
			if err := h.sbTemplates.DB().LockXact(tc, "platform-run:"+c.es.OwningInstallation()); err != nil {
				return err
			}
			if _, err := h.managedBuildRegistry(tc, c); err != nil {
				return err
			}
		}
		if err := h.workerAdmission(tc, c, b.BuildID, active); err != nil {
			return err
		}
		var cur sandboxTemplateDoc
		found, err := h.sbTemplates.GetForUpdate(tc, t.ID, &cur)
		if err != nil {
			return err
		}
		if !found || cur.Deleting || cur.ProjectID != t.ProjectID {
			return errBuildPinState
		}
		cb := cur.build(b.BuildID)
		if cb == nil || cb.Import != nil || cb.Status != sandbox.BuildWaiting || cb.CancelRequested {
			return errBuildPinState
		}
		if cb.Registry != nil && (b.Registry == nil || cb.Registry.Operation != b.Registry.Operation || cb.Registry.State != buildPinned) {
			return errBuildPinState
		}
		cb.From, cb.StartCmd, cb.ReadyCmd = b.From, b.StartCmd, b.ReadyCmd
		cb.User, cb.Workdir, cb.StartAsRoot = b.User, b.Workdir, b.StartAsRoot
		cb.Status = sandbox.BuildBuilding
		now := time.Now().UTC()
		cb.LaunchStartedAt = &now
		_, err = h.sbTemplates.Replace(tc, cur.ID, &cur)
		if err == nil {
			// Keep the live ledger receipts (embedded operation identity is not a
			// JSON capability). The row CAS above verified this exact generation.
			registry := b.Registry
			*b = *cb
			b.Registry = registry
		}
		return err
	})
}

// recordBuildCancellation is an intent, NOT proof that Kubernetes had no effect.
// UNKNOWN registry receipts remain held, and sync may only finish them using the
// exact owned pod's positive terminal observation. There is no public cancel API.
func (h *Handler) recordBuildCancellation(ctx context.Context, t *sandboxTemplateDoc, b *templateBuild) {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), buildCompensationTimeout)
	defer cancel()
	_ = h.sbTemplates.DB().WithTx(cleanup, func(tc context.Context) error {
		var cur sandboxTemplateDoc
		found, err := h.sbTemplates.GetForUpdate(tc, t.ID, &cur)
		if err != nil || !found || cur.ProjectID != t.ProjectID {
			return err
		}
		cb := cur.build(b.BuildID)
		if cb == nil || buildTerminal(cb) {
			return nil
		}
		cb.CancelRequested = true
		_, err = h.sbTemplates.Replace(tc, cur.ID, &cur)
		return err
	})
}

func (h *Handler) managedBuildRegistry(ctx context.Context, c *e2bCaller) (*externalservice.ExternalService, error) {
	closed := e2bStatusErr{http.StatusServiceUnavailable, managedBuildsOff.Message}
	cfg := c.ss.Config()
	if store, err := h.buildPinStore(cfg); err != nil || store == nil || c.readOnly || !cfg.Import.Managed || cfg.RuntimeClass != "gvisor" || cfg.Import.WorkerImage == "" {
		return nil, closed
	}
	reg, err := h.managedTemplateRegistry(ctx, c.proj, c.es, cfg, templateBuildAccess)
	if err != nil {
		return nil, closed
	}
	return reg, nil
}

func (h *Handler) launchManagedBuild(ctx context.Context, c *e2bCaller, req sandbox.BuildRequest, base *buildBase, fromImage, fromTemplate string) error {
	reg, err := h.managedBuildRegistry(ctx, c)
	if err != nil {
		return err
	}
	req.ManagedPull, err = managedTemplatePull(reg, req.ProjectID)
	if err != nil {
		return err
	}
	var source string
	if req.BaseAuth == sandbox.BaseAuthRegistry {
		source = req.Base
	}
	req.BaseDockerConfig, req.ManagedPush, err = h.issueAttemptAuth(ctx, reg.ID, req.ProjectID, req.BuildID, source, req.Image)
	if err != nil {
		return err
	}
	// Token writes must have committed before a worker can use either of them.
	return h.withSandboxStart(ctx, c.es.ID, func(tc context.Context) error {
		return h.sbTemplates.DB().WithTx(tc, func(tc context.Context) error {
			installation := c.es.OwningInstallation()
			if err := h.sbTemplates.DB().LockXact(tc, "platform-run:"+installation); err != nil {
				return err
			}
			current, err := h.svc.GetProjectByID(tc, c.proj.ID)
			if err != nil {
				return err
			}
			if err = refuseNewUsage(current); err != nil {
				return err
			}
			sb, err := h.esSvc.Get(tc, c.es.ID)
			if err != nil {
				return err
			}
			cfg := sb.SandboxConfig().WithDefaults()
			if !sb.IsSandbox() || sb.OwningInstallation() != installation || cfg.Import.RegistryID != reg.ID || cfg.Import.WorkerImage != c.ss.Config().Import.WorkerImage || cfg.TemplateRegistry != c.ss.Config().TemplateRegistry || cfg.Kubeconfig != c.ss.Config().Kubeconfig || !cfg.Shared || cfg.RuntimeClass != "gvisor" {
				return errBuildPinState
			}
			fresh := *c
			fresh.es, fresh.proj = sb, current
			if _, err = h.managedBuildRegistry(tc, &fresh); err != nil {
				return err
			}
			// Use the current provider's catalog and recheck the frozen parent generation.
			fresh.ss, err = h.sandboxFor(sb)
			if err != nil {
				return err
			}
			parent, err := h.resolveBase(tc, &fresh, fromImage, fromTemplate, nil)
			if err != nil || parentFingerprint(parent) != parentFingerprint(base) {
				return errBuildPinState
			}
			var site struct {
				Spec struct {
					Network  struct{ Prefix string }
					Registry struct{ Address string }
				}
			}
			if ok, err := h.regTokens.DB().C("platformInstallation").Get(tc, installation, &site); err != nil || !ok {
				return errBuildPinState
			}
			req.PlatformPrefix, req.RegistryAddress = site.Spec.Network.Prefix, site.Spec.Registry.Address
			return fresh.ss.StartBuild(tc, req)
		})
	})
}
