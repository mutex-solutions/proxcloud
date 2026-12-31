package kamaji

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"
)

// The caller stays connected when the lease is lost. A new holder can have
// written its own Application by the time a slow placement finishes.
func TestClusterEditStopsOnLeaseLoss(t *testing.T) {
	for _, tt := range []struct {
		name   string
		nested bool
	}{{"direct", false}, {"nested", true}} {
		t.Run(tt.name, func(t *testing.T) {
			api := &crossAPI{fakeAPI: newFakeAPI()}
			const key = "argocd/pc-c-1"
			api.apps[key] = crossApp("pve1=9201")
			svc := NewWithAPI(api, testCfg(), "svc-1")
			var expire context.CancelFunc
			taken, released := 0, 0
			svc.AppLock = func(ctx context.Context, _ string, _, _ time.Duration) (context.Context, func(), bool, error) {
				taken++
				work, cancel := context.WithCancel(ctx)
				expire = cancel
				return work, func() { released++; cancel() }, true, nil
			}
			ctx := t.Context()
			if tt.nested {
				var free func()
				var err error
				ctx, free, err = svc.HoldApp(ctx, "pc-c-1")
				if err != nil {
					t.Fatal(err)
				}
				defer func() {
					free()
					if released != 1 {
						t.Errorf("inner edit released the outer lock: releases after outer cleanup = %d, want 1", released)
					}
				}()
			}
			applied := false
			api.beforeApply = func() { applied = true }
			err := svc.PatchClusterValues(ctx, "pc-c-1", func(values map[string]any) error {
				expire()
				api.apps[key] = crossApp("pve1=9202")
				values["kubernetesVersion"] = "v1.32.0"
				return nil
			})
			values := dig(api.apps[key], "spec", "source", "helm", "valuesObject").(map[string]any)
			groups := GroupPlacements(values)
			wantReleased := 1
			if tt.nested {
				wantReleased = 0 // the outer caller still owns release
			}
			if !errors.Is(err, context.Canceled) || applied || taken != 1 || released != wantReleased ||
				t.Context().Err() != nil || len(groups) != 1 || groups[0].Image != "pve1=9202" || values["kubernetesVersion"] != "v1.31.0" {
				t.Errorf("err=%v, applied=%v, locks=%d/%d, parent err=%v, version=%v, groups=%v",
					err, applied, taken, released, t.Context().Err(), values["kubernetesVersion"], groups)
			}
		})
	}
}

type leasePruneAPI struct {
	*crossAPI
	expire      context.CancelFunc
	afterDelete bool
	attempts    []string
}

func (a *leasePruneAPI) GetApplication(ctx context.Context, ns, name string) (map[string]any, error) {
	app, err := a.crossAPI.GetApplication(ctx, ns, name)
	if !a.afterDelete {
		a.expire() // a newer edit could now be using the deployment that was due
	}
	return app, err
}

func (a *leasePruneAPI) DeleteCR(ctx context.Context, group, version, plural, ns, name string) error {
	a.attempts = append(a.attempts, name)
	err := a.crossAPI.DeleteCR(ctx, group, version, plural, ns, name)
	if a.afterDelete {
		a.expire()
	}
	return err
}

func TestClusterPruneStopsOnLeaseLoss(t *testing.T) {
	for _, tt := range []struct {
		name        string
		afterDelete bool
	}{{"before-first-delete", false}, {"after-first-delete", true}} {
		t.Run(tt.name, func(t *testing.T) {
			api := &leasePruneAPI{crossAPI: &crossAPI{fakeAPI: newFakeAPI()}, afterDelete: tt.afterDelete}
			api.apps["argocd/pc-c-1"] = crossApp("pve1=9201")
			first := "pc-c-1-retired-pve1"
			for _, name := range []string{first, "pc-c-1-retired-pve2"} {
				api.mds = append(api.mds, map[string]any{"metadata": map[string]any{"name": name, "labels": map[string]any{
					labelClusterName: "pc-c-1", labelNodeGroup: "retired"}}})
			}
			svc := NewWithAPI(api, testCfg(), "svc-1")
			released := 0
			svc.AppLock = func(ctx context.Context, _ string, _, _ time.Duration) (context.Context, func(), bool, error) {
				work, cancel := context.WithCancel(ctx)
				api.expire = cancel
				return work, func() { released++; cancel() }, true, nil
			}
			gone, err := svc.PruneMachineDeployments(t.Context(), "p1", "pc-c-1")
			var want []string
			if tt.afterDelete {
				want = []string{first}
			}
			if !errors.Is(err, context.Canceled) || !slices.Equal(gone, want) || !slices.Equal(api.attempts, want) ||
				len(api.deleted) != len(want) || released != 1 || t.Context().Err() != nil {
				t.Errorf("err=%v, gone=%v, attempts=%v, deletes=%v, releases=%d, parent err=%v; want %v",
					err, gone, api.attempts, api.deleted, released, t.Context().Err(), want)
			}
		})
	}
}

func TestClusterPlatformAccessStopsOnLeaseLoss(t *testing.T) {
	cfg, spec := testCfg(), testSpec()
	api := newFakeAPI()
	svc := NewWithAPI(api, cfg, "svc-1")
	app := jsonCopy(BuildApplication(cfg, spec, "svc-1", "0.1.10", BuildValues(cfg, spec)))
	meta := app["metadata"].(map[string]any)
	meta["uid"], meta["resourceVersion"] = "u", "7"
	app["status"] = map[string]any{"sync": map[string]any{"status": "Synced", "comparedTo": jsonCopy(app["spec"])}}
	released := 0
	svc.AppLock = func(ctx context.Context, _ string, _, _ time.Duration) (context.Context, func(), bool, error) {
		work, cancel := context.WithCancel(ctx)
		cancel() // the worker was delayed immediately after acquisition
		return work, func() { released++ }, true, nil
	}
	err := svc.syncPlatformAccess(t.Context(), app, spec.ID, func(context.Context, map[string]any, string) ([]string, error) {
		return []string{"192.0.2.20/32"}, nil
	})
	if !errors.Is(err, context.Canceled) || api.patch != nil || released != 1 || t.Context().Err() != nil {
		t.Errorf("err=%v, patch=%v, releases=%d, parent err=%v", err, api.patch, released, t.Context().Err())
	}
}
