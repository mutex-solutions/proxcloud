package project

import (
	"context"
	"maps"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

type bucketDetailReader func(ctx context.Context, es *externalservice.ExternalService, p *Project, region string) (func(context.Context, string) (map[string]any, error), error)

// Keep the cached bucket fields on failure. The readback marker belongs to this
// detail GET alone; neither the cache row nor a list may store or reuse it.
func (h *Handler) bucketDetail(ctx context.Context, p *Project, es *externalservice.ExternalService, row *cloud.CloudResource) *cloud.CloudResource {
	return h.bucketDetailWith(ctx, p, es, row, func(ctx context.Context, es *externalservice.ExternalService, p *Project, region string) (func(context.Context, string) (map[string]any, error), error) {
		cc, err := h.cephClientForProject(ctx, es, p, region)
		if err != nil {
			return nil, err
		}
		return cc.GetBucketDetails, nil
	})
}

func (h *Handler) bucketDetailWith(ctx context.Context, p *Project, es *externalservice.ExternalService, row *cloud.CloudResource, open bucketDetailReader) *cloud.CloudResource {
	if row == nil || row.Type != cloud.TypeBucket || p == nil || p.ID == "" || row.ProjectID != p.ID {
		return row
	}
	out := *row
	out.Data = maps.Clone(row.Data)
	if out.Data == nil {
		out.Data = map[string]any{}
	}
	out.Data["objectLockReadback"] = "unavailable"
	if name, ok := row.Data["bucketName"].(string); ok && name != "" && name != row.ExternalID {
		return &out
	}
	if es == nil || !es.IsObjectStore() || es.ID != row.ServiceID || !p.HasService(es.ID) || row.ID == "" || row.ExternalID == "" || open == nil {
		return &out
	}
	region := p.ServiceRegion(es.ID)
	if region == "" {
		region = h.defaultRegion
	}
	readBucket, err := open(ctx, es, p, region)
	if err != nil || readBucket == nil {
		return &out
	}
	refreshed := *row
	locked, live := h.refreshBucket(ctx, &refreshed, readBucket)
	out = refreshed
	out.Data = maps.Clone(refreshed.Data)
	if out.Data == nil {
		out.Data = map[string]any{}
	}
	if live {
		out.Data["objectLockEnabled"] = locked
		out.Data["objectLockReadback"] = "live"
	} else {
		out.Data["objectLockReadback"] = "unavailable"
	}
	return &out
}
