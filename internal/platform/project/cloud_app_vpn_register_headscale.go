package project

import (
	"context"

	"github.com/mutex-solutions/proxcloud/internal/apps"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

func (h *Handler) registerVPNHeadscale() {
	h.appHooks[apps.VPNNetworks+"/"+headscaleApp] = appHook{
		Check: h.vpnAppCheck, Rules: h.vpnAppRules, BeforeApply: h.vpnBeforeApply, AfterRun: h.vpnAfterRun,
		View: func(ctx context.Context, row *cloud.CloudResource, a *appRow, in *appInstance) (appHookView, error) {
			v, err := h.vpnView(ctx, row, a, in)
			if err != nil {
				return appHookView{}, err
			}
			policy, hide := h.vpnHeadscaleView(ctx, row, a, in)
			v.Policy = policy
			return appHookView{VPN: &v, HideLinks: hide}, nil
		},
	}
}
