package project

import (
	"context"
	"reflect"
	"strings"

	"github.com/actions/scaleset"
	"github.com/mutex-solutions/proxcloud/internal/cloud/runners"
	"github.com/mutex-solutions/proxcloud/internal/githubapp"
)

// SDKRunnerRegistrar constructs the runtime adapter, not an activation switch.
// Only a qualified site may inject it into the VM runtime. Its methods run
// under Store.WithVMWork; no network call runs inside a database transaction.
func (h *Handler) SDKRunnerRegistrar() runners.RunnerRegistrar {
	return runners.NewSDKRegistrar(h.runnerRegistrarScope)
}

// fenceRunnerRemoval is fenceRunnerSet for the registration of a VM that is on its way out, in a pool of any state.
func (h *Handler) fenceRunnerRemoval(ctx context.Context, p runners.Pool, binding runners.Binding, s *runners.Store) error {
	db := h.cloud.DB()
	if err := db.LockXact(ctx, pveQuotaLock(p.ServiceID, p.ProjectID)); err != nil {
		return err
	}
	var proj Project
	if ok, err := db.C("project").GetForUpdate(ctx, p.ProjectID, &proj); err != nil || !ok {
		return runners.ErrBlocked
	}
	if err := h.checkRunnerRemovalRevision(ctx, &proj, binding); err != nil {
		return err
	}
	return verifyRunnerPollScope(ctx, s, p)
}

func (h *Handler) runnerRegistrarScope(ctx context.Context, p runners.Pool, v runners.VM) (runners.RegistrarScope, error) {
	if h == nil || h.cloud == nil || h.runnerLinks == nil || h.runnerGate == nil {
		return runners.RegistrarScope{}, runners.ErrBlocked
	}
	var sdk *scaleset.Client
	var a runners.Admission
	var err error
	// Removing what is already ours needs only the grant of the same installation: neither an open site nor an
	// enabled project. Everything else, minting above all, needs the full admission.
	removal := p.State == runners.Draining || v.State == runners.Removing
	if removal {
		sdk, a.Binding, err = h.runnerRemovalSDK(ctx, p)
		a.ScaleSetID = p.ScaleSetID
	} else {
		sdk, a, err = h.runnerScaleSetSDKForVM(ctx, p, &v)
	}
	if err != nil || sdk == nil {
		return runners.RegistrarScope{}, runners.ErrBlocked
	}
	db := h.cloud.DB()
	store := runners.NewStore(db)
	verify := func(ctx context.Context) error {
		return db.WithTx(ctx, func(tc context.Context) error {
			if removal {
				if err := h.fenceRunnerRemoval(tc, p, a.Binding, store); err != nil {
					return err
				}
			} else if err := h.fenceRunnerSet(tc, p, a.Binding, store, false, nil); err != nil {
				return err
			}
			if v.Runtime == runners.MintIntent && v.State == runners.Starting && v.RunnerID == 0 {
				if err := store.VerifyVMAdmission(tc, p, v.ID, a); err != nil {
					return err
				}
			}
			var current runners.VM
			ok, err := db.C("runner_vm").GetForUpdate(tc, v.ID, &current)
			if err != nil || !ok || !reflect.DeepEqual(current, v) {
				return runners.ErrConflict
			}
			return nil
		})
	}
	// Never use a GitHub identity supplied by a browser or the site adapter.
	// Re-read the scoped App for organization detail; its read-only grant is
	// independent of the SDK's short-lived registration authority.
	status := func(ctx context.Context, id int64, name string) (githubapp.RunnerStatus, error) {
		if err := verify(ctx); err != nil {
			return githubapp.RunnerStatus{}, err
		}
		var app *githubapp.Client
		var proof githubapp.RunnerOrganization
		err := db.WithTx(ctx, func(tc context.Context) error {
			var project Project
			ok, err := db.C("project").GetForUpdate(tc, p.ProjectID, &project)
			if err != nil || !ok {
				return runners.ErrBlocked
			}
			var grant runnerGrant
			if removal {
				app, grant, proof, err = h.runnerRemovalGrant(tc, &project)
			} else {
				app, grant, proof, err = h.runnerAuthorization(tc, &project)
			}
			if err != nil || app == nil || !removal && grant.Revision != a.Binding.GrantRevision || proof.InstallationID != a.Binding.InstallationID || !strings.EqualFold(proof.Organization, p.Organization) {
				return runners.ErrBlocked
			}
			return nil
		})
		if err != nil {
			return githubapp.RunnerStatus{}, err
		}
		if removal {
			return app.RunnerRemovalStatus(ctx, proof, p.Binding.GroupID, id, name)
		}
		return app.PrivateRunnerStatus(ctx, proof, p.Group, p.Binding.GroupID, id, name)
	}
	if err := verify(ctx); err != nil {
		return runners.RegistrarScope{}, err
	}
	return runners.RegistrarScope{Client: sdk, Admission: a, Verify: verify, Status: status}, nil
}
