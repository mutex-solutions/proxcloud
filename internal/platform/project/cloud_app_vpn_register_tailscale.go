package project

import (
	"context"

	"github.com/mutex-solutions/proxcloud/internal/apps"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

func (h *Handler) registerVPNTailscale() {
	h.appHooks[apps.VPNNetworks+"/"+tailscaleApp] = appHook{
		Check: h.vpnAppCheck, Rules: h.vpnAppRules, BeforeApply: h.vpnBeforeApply, AfterRun: h.vpnAfterRun,
		View: func(ctx context.Context, row *cloud.CloudResource, a *appRow, in *appInstance) (appHookView, error) {
			v, err := h.vpnView(ctx, row, a, in)
			return appHookView{VPN: &v}, err
		},
	}
}
