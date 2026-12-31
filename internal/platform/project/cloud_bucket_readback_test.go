package project

import (
	"context"
	"errors"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

func TestBucketDetailDoesNotPromoteCachedObjectLock(t *testing.T) {
	for _, mode := range []string{"offline", "unattached", "wrong bucket", "wrong provider", "non-object-store", "missing service", "missing cloud repo"} {
		t.Run(mode, func(t *testing.T) {
			p := &Project{ID: "p1", Status: StatusEnabled, Services: []any{map[string]any{"serviceId": "s3", "region": "us-east-1"}}}
			es := &externalservice.ExternalService{ID: "s3", Config: map[string]any{"provider": "ceph-s3"}}
			data := map[string]any{"bucketName": "b1", "objectLockEnabled": true, "objectLockReadback": "live"}
			row := &cloud.CloudResource{Type: cloud.TypeBucket, ID: "row1", ServiceID: "s3", ExternalID: "b1", ProjectID: p.ID, Region: "us-east-1", Data: data}
			switch mode {
			case "unattached":
				p.Services = nil
			case "wrong bucket":
				data["bucketName"] = "other"
			case "wrong provider":
				es.ID = "other"
			case "non-object-store":
				es.Config["provider"] = "proxmox"
			case "missing service":
				es = nil
			}
			calls := 0
			h := &Handler{}
			out := h.bucketDetailWith(t.Context(), p, es, row, func(context.Context, *externalservice.ExternalService, *Project, string) (func(context.Context, string) (map[string]any, error), error) {
				calls++
				if mode == "missing cloud repo" {
					return func(context.Context, string) (map[string]any, error) {
						return map[string]any{"bucketName": "b1", "objectLockEnabled": false}, nil
					}, nil
				}
				return nil, errors.New("offline")
			})
			if out == row || out.Data["objectLockReadback"] != "unavailable" || out.Data["objectLockEnabled"] != true || data["objectLockReadback"] != "live" {
				t.Fatalf("stale lock promoted or original cache mutated: out=%v orig=%v", out.Data, data)
			}
			if (calls == 1) != (mode == "offline" || mode == "missing cloud repo") {
				t.Fatalf("client lookups=%d", calls)
			}
		})
	}
}
