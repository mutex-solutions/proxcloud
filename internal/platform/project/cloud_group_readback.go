package project

import (
	"context"
	"maps"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// Keep the portal-only description and the original cached rules on failure.
// The marker belongs to this GET alone; neither a sync nor a list may reuse it.
func (h *Handler) groupDetail(ctx context.Context, p *Project, es *externalservice.ExternalService, row *cloud.CloudResource) *cloud.CloudResource {
	if row == nil || row.Type != cloud.TypeSecurityGroup || p == nil || p.ID == "" || row.ProjectID != p.ID {
		return row
	}
	out := *row
	out.Data = maps.Clone(row.Data)
	if out.Data == nil {
		out.Data = map[string]any{}
	}
	group, _ := row.Data["securityGroup"].(map[string]any)
	group = maps.Clone(group)
	if group == nil {
		group = map[string]any{}
	}
	out.Data["securityGroup"] = group
	group["rulesReadback"] = "unavailable"
	name, _ := group["name"].(string)
	if es == nil || !es.IsProxmox() || es.IsDisabled() || h.pveFor == nil || !p.IsEnabled() || !p.HasService(es.ID) || es.ID != row.ServiceID ||
		row.ID == "" || row.ExternalID == "" || group["id"] != row.ExternalID || name == "" || row.Region == "" || row.Region != h.pveRegion(p, es) {
		return &out
	}
	ps, err := h.pveFor(es)
	if err != nil || ps == nil || ps.ServiceID != es.ID {
		return &out
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if rules, ok := ps.ReadGroupRules(ctx, p.ID, row.ExternalID, name); ok {
		group["security_group_rules"], group["rulesReadback"] = rules, "live"
	}
	return &out
}
