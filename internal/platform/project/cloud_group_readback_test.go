package project

import (
	"errors"
	"reflect"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

func TestGroupDetailDoesNotPromoteCachedRules(t *testing.T) {
	for _, mode := range []string{"offline", "disabled provider", "disabled project", "unattached", "wrong region", "wrong group", "wrong provider", "wrong client", "missing service"} {
		t.Run(mode, func(t *testing.T) {
			p := &Project{ID: "p1", Status: StatusEnabled, Services: []any{map[string]any{"serviceId": "compute", "region": "west"}}}
			es := &externalservice.ExternalService{ID: "compute", Config: map[string]any{"provider": "proxmox"}}
			cached := []any{map[string]any{"id": "old"}}
			group := map[string]any{"id": "g1234567", "name": "web", "description": "portal only", "security_group_rules": cached, "rulesReadback": "live"}
			row := &cloud.CloudResource{Type: cloud.TypeSecurityGroup, ID: "row1", ServiceID: "compute", ExternalID: "g1234567", ProjectID: p.ID, Region: "west", Data: map[string]any{"securityGroup": group}}
			switch mode {
			case "disabled provider":
				es.Status = externalservice.StatusDisabled
			case "disabled project":
				p.Status = StatusDisabled
			case "unattached":
				p.Services = nil
			case "wrong region":
				row.Region = "east"
			case "wrong group":
				group["id"] = "g7654321"
			case "wrong provider":
				es.ID = "other"
			case "missing service":
				es = nil
			}
			calls := 0
			h := &Handler{pveFor: func(*externalservice.ExternalService) (*pve.Service, error) {
				calls++
				if mode == "wrong client" {
					return &pve.Service{ServiceID: "other"}, nil
				}
				return nil, errors.New("offline")
			}}
			out := h.groupDetail(t.Context(), p, es, row)
			g := out.Data["securityGroup"].(map[string]any)
			if g["rulesReadback"] != "unavailable" || !reflect.DeepEqual(g["security_group_rules"], cached) || g["description"] != "portal only" || group["rulesReadback"] != "live" || out == row {
				t.Fatal("stale data marked fresh, cache changed, or portal description lost")
			}
			if (calls == 1) != (mode == "offline" || mode == "wrong client") {
				t.Fatalf("provider lookups=%d", calls)
			}
		})
	}
}
