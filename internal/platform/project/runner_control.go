package project

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/actions/scaleset"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/runners"
	"github.com/mutex-solutions/proxcloud/internal/githubapp"
)

// RunnerController requires both an injected site gate and a runtime adapter.
// The runtime check only proves wiring, never image/network release evidence;
// each resume, set and VM write independently obtains an admission verdict.
func (h *Handler) RunnerController(runtimeReady func() bool, log *slog.Logger) (*runners.Controller, error) {
	if h.cloud == nil || h.runnerGate == nil || h.runnerLinks == nil || h.pveFor == nil || h.pveReservations == nil || h.sdnLock == nil || runtimeReady == nil || !runtimeReady() {
		return nil, runners.ErrBlocked
	}
	return &runners.Controller{
		Source: runners.NewStore(h.cloud.DB()), Log: log,
		Pass: func(ctx context.Context, work runners.PoolWork) error {
			// A runtime outage stops new work but must not disable the
			// deadline/cleanup pass for an already owned VM.
			return runnerControllerError(h.reconcileRunnerControl(ctx, work))
		},
	}, nil
}

func runnerControllerError(err error) error {
	var status *githubapp.StatusError
	if errors.As(err, &status) && (status.RetryAfter > 0 || status.Status == 429) {
		return &runners.RetryAfterError{After: status.RetryAfter}
	}
	return err
}

func (h *Handler) reconcileRunnerControl(ctx context.Context, work runners.PoolWork) error {
	s := runners.NewStore(h.cloud.DB())
	p, err := s.Get(ctx, work.ProjectID, work.PoolID)
	if err != nil {
		return err
	}
	if p.Binding.InstallationID != work.InstallationID {
		return runners.ErrConflict
	}
	switch p.Control {
	case runners.ResumePool:
		if !h.managedRunnersEnabled() && !p.SetCreatePending {
			return runners.ErrBlocked
		}
		if err := h.ReconcileRunnerScaleSet(ctx, p.ProjectID, p.ID, false); err != nil {
			return err
		}
		if p.SetCreatePending {
			// Recovery only clears the intent: a new pass must reauthorize the create. Pending, so that a create GitHub
			// keeps refusing is tried again more and more slowly instead of using up the installation's rate limit.
			return runners.ErrVMPending
		}
		return h.finishRunnerResume(ctx, s, p.ProjectID, p.ID)
	case runners.DeletePool:
		if p.State != runners.Paused || p.Stored != p.Acknowledged {
			return h.ReconcileRunnerListener(ctx, p.ProjectID, p.ID)
		}
		if p.ScaleSetID != 0 || p.SetCreatePending {
			if err := h.ReconcileRunnerScaleSet(ctx, p.ProjectID, p.ID, true); err != nil {
				return err
			}
		}
		return h.finishRunnerDelete(ctx, s, p.ProjectID, p.ID)
	case "":
		return h.ReconcileRunnerListener(ctx, p.ProjectID, p.ID)
	default:
		return runners.ErrConflict
	}
}

func (h *Handler) finishRunnerResume(ctx context.Context, s *runners.Store, project, id string) error {
	return s.WithListener(ctx, project, id, func(work context.Context, p runners.Pool) error {
		if p.Control != runners.ResumePool || p.ScaleSetID <= 0 {
			return runners.ErrConflict
		}
		sdk, a, err := h.runnerScaleSetSDK(work, p)
		if err != nil {
			return err
		}
		set, err := runners.NewScaleSet(sdk, p, a.Binding)
		if err != nil {
			return err
		}
		if _, err := set.Read(work); err != nil {
			return err
		}
		return h.cloud.DB().WithTx(work, func(tc context.Context) error {
			if err := h.fenceRunnerSet(tc, p, a.Binding, s, true, nil); err != nil {
				return err
			}
			_, err := s.Change(tc, project, id, func(current *runners.Pool, live int) error {
				return current.FinishResume(live, a, time.Now().UTC())
			})
			return err
		})
	})
}

func (h *Handler) finishRunnerDelete(ctx context.Context, s *runners.Store, project, id string) error {
	db := h.cloud.DB()
	return s.WithListener(ctx, project, id, func(work context.Context, p runners.Pool) error {
		if p.Control != runners.DeletePool {
			return runners.ErrConflict
		}
		return db.WithTx(work, func(tc context.Context) error {
			if err := db.LockXact(tc, pveQuotaLock(p.ServiceID, project)); err != nil {
				return err
			}
			if err := s.VerifySetQuiescent(tc, p); err != nil {
				return err
			}
			row, err := h.cloud.FindByServiceIDAndExternalID(tc, p.ServiceID, "runner-pool-"+id)
			if err != nil {
				return err
			}
			if row == nil || row.Type != cloud.TypeRunnerPool || row.ProjectID != project {
				return runners.ErrConflict
			}
			if err := s.Delete(tc, project, id); err != nil {
				return err
			}
			return h.cloud.DeleteAndArchive(tc, row, time.Now().UTC())
		})
	})
}

// runnerRemovalGrant only authorizes removing a ledger-owned quiescent scale
// set. Project suspension/deletion and capacity loss are not reasons to retain
// an otherwise removable set. It still requires the original grant/registration,
// same App installation and organization, and a freshly verified private group.
func (h *Handler) runnerRemovalGrant(ctx context.Context, proj *Project) (*githubapp.Client, runnerGrant, githubapp.RunnerOrganization, error) {
	g := h.runnerLinks
	if g == nil || !g.projects[proj.ID] {
		return nil, runnerGrant{}, githubapp.RunnerOrganization{}, runners.ErrBlocked
	}
	client, generation, err := g.app(ctx, githubapp.Runners)
	if err != nil {
		return nil, runnerGrant{}, githubapp.RunnerOrganization{}, err
	}
	grant, proof, err := h.runnerGrant(ctx, proj, generation)
	return client, grant, proof, err
}

func (h *Handler) runnerRemovalSDK(ctx context.Context, p runners.Pool) (*scaleset.Client, runners.Binding, error) {
	binding := p.Binding
	binding.CheckedAt = time.Now().UTC()
	var app *githubapp.Client
	var proof githubapp.RunnerOrganization
	db := h.cloud.DB()
	err := db.WithTx(ctx, func(tc context.Context) error {
		var proj Project
		if ok, err := db.C("project").GetForUpdate(tc, p.ProjectID, &proj); err != nil || !ok {
			return runners.ErrBlocked
		}
		var grant runnerGrant
		var err error
		app, grant, proof, err = h.runnerRemovalGrant(tc, &proj)
		if err != nil {
			return err
		}
		return runnerRemovalMatches(&proj, binding, grant, proof)
	})
	if err != nil {
		return nil, binding, err
	}
	sdk, err := app.RunnerScaleSetSDK(ctx, proof, p.Group, p.Binding.GroupID)
	return sdk, binding, err
}

func (h *Handler) checkRunnerRemovalRevision(ctx context.Context, proj *Project, binding runners.Binding) error {
	_, grant, proof, err := h.runnerRemovalGrant(ctx, proj)
	if err != nil {
		return err
	}
	return runnerRemovalMatches(proj, binding, grant, proof)
}

func runnerRemovalMatches(proj *Project, binding runners.Binding, grant runnerGrant, proof githubapp.RunnerOrganization) error {
	if binding.ProjectID != proj.ID || binding.GrantRevision == "" || grant.Revision != binding.GrantRevision || binding.InstallationID <= 0 || proof.InstallationID != binding.InstallationID || !strings.EqualFold(proof.Organization, binding.Organization) {
		return runners.ErrBlocked
	}
	return nil
}

// There is no default site/guest runtime in this binary. A future qualified
// composition supplies this check; an operator boolean cannot fake evidence.
func (h *Handler) ConfigureRunnerController(enabled bool, runtimeReady func() bool) error {
	if !enabled {
		h.runnerControllerReady = nil
		return nil
	}
	if _, err := h.RunnerController(runtimeReady, nil); err != nil {
		return err
	}
	h.runnerControllerReady = runtimeReady
	return nil
}

func (h *Handler) managedRunnersEnabled() bool {
	return h.runnerControllerReady != nil && h.runnerControllerReady()
}

// runnerRuntimeOwnsVM is a composition seam for the boot/registration slice.
// This predicate must follow the persisted VM owner, not live readiness.
func runnerRuntimeOwnsVM(v runners.VM) bool {
	return v.Runtime != ""
}

// ActiveRunnerController exposes the configured controller to startup only.
func (h *Handler) ActiveRunnerController(log *slog.Logger) (*runners.Controller, error) {
	return h.RunnerController(h.runnerControllerReady, log)
}

var _ runners.WorkSource = (*runners.Store)(nil)
