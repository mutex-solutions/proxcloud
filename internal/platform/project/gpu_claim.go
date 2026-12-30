package project

import (
	"errors"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

var errGPUClaim = errors.New("GPU claim ownership cannot be confirmed")

// A queued VM owns exactly one reservation for its entire build generation,
// across job retries. A provider VM number alone is never an incarnation.
type vmGPUClaim struct {
	Generation string `json:"generation"` // portal build key, not the human name
	JobID      string `json:"jobId"`
	RowID      string `json:"rowId"`
	Attempt    string `json:"attempt,omitempty"`
	VMID       int    `json:"vmid,omitempty"`
	UUID       string `json:"uuid,omitempty"`
}

// bindVMGPUClaim is also the replay fence. Same assignment returns the prior
// checkpoint without resetting a later attempt or physical observation.
func bindVMGPUClaim(r PVEReservation, b *pveServerBuild) (vmGPUClaim, error) {
	req := b.Plan.Req
	model := cloud.NormalizeGPUAlias(req.Spec.GPUModel)
	if b.ID == "" || b.JobID == "" || b.RowID == "" || r.ID == "" || r.ID != b.Plan.ReservationID || r.ProjectID != b.ProjectID || req.ProjectID != b.ProjectID || r.ServiceID != b.ServiceID || r.Holder != "" || r.Servers != 1 || r.Node == "" || r.Node != req.TargetNode || r.GPUCount <= 0 || r.GPUCount != req.Spec.GPUCount || r.GPUModel == "" || r.GPUModel != model || len(r.GPUMappings) != r.GPUCount || !slices.Equal(r.GPUMappings, req.GPUMappingIDs) {
		return vmGPUClaim{}, errGPUClaim
	}
	seen := map[string]bool{}
	for _, id := range r.GPUMappings {
		if id == "" || seen[id] {
			return vmGPUClaim{}, errGPUClaim
		}
		seen[id] = true
	}
	if old := r.GPUClaim; old != nil {
		if old.Generation != b.ID || old.JobID != b.JobID || old.RowID != b.RowID {
			return vmGPUClaim{}, errGPUClaim
		}
		return *old, nil
	}
	return vmGPUClaim{Generation: b.ID, JobID: b.JobID, RowID: b.RowID}, nil
}

// missingVMGPUs accounts only the difference not already in provider inventory.
// Unconfirmed holds count in full. A reused VM number, duplicate row, or two
// claims for the same incarnation cannot give a caller extra room.
func missingVMGPUs(held []PVEReservation, rows []cloud.CloudResource) (map[string]int, error) {
	type key struct{ project, service, id string }
	inventory := map[key]*cloud.CloudResource{}
	seen := map[key]bool{}
	out := map[string]int{}
	for i := range rows {
		r := &rows[i]
		if r.Type != cloud.TypeServer {
			continue
		}
		k := key{r.ProjectID, r.ServiceID, r.ExternalID}
		if _, dup := inventory[k]; dup {
			inventory[k] = nil
		} else {
			inventory[k] = r
		}
	}
	for _, h := range held {
		if h.ClusterClaim != nil {
			covered, err := clusterClaimCovered(h, rows)
			if err != nil {
				return nil, err
			}
			if covered {
				continue
			}
		}
		n := h.GPUCount
		if n <= 0 {
			continue
		}
		c := h.GPUClaim
		if c != nil && c.UUID != "" {
			if _, err := uuid.Parse(c.UUID); err != nil || c.VMID <= 0 || c.Attempt == "" || c.Generation == "" || c.JobID == "" || c.RowID == "" {
				return nil, errGPUClaim
			}
			k := key{h.ProjectID, h.ServiceID, strconv.Itoa(c.VMID)}
			if seen[k] {
				return nil, errGPUClaim
			}
			seen[k] = true
			if r, found := inventory[k]; found {
				if r == nil {
					return nil, errGPUClaim
				}
				u, _ := r.Data["pveUUID"].(string)
				if !strings.EqualFold(u, c.UUID) {
					return nil, errGPUClaim
				}
				got, ok := cloud.GPUUsageFromResources([]cloud.CloudResource{*r})
				if !ok {
					return nil, cloud.ErrGPUUsageIncomplete
				}
				n = max(0, n-got[h.GPUModel])
			}
		}
		out[h.GPUModel] += n
	}
	return out, nil
}
