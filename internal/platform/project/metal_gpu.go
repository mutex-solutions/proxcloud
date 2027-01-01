package project

import (
	"context"
	"slices"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

// gpusHeld is how many GPUs of each model the project holds beyond those of its rows: what the node groups of its clusters
// may still get (kamajiGPUsHeld), and the cards of the physical servers that are installed, erased or in quarantine. A
// delivered one has a row and counts there, so each card counts once in every state of its rental. live as in kamajiGPUsHeld.
func (h *Handler) gpusHeld(ctx context.Context, projectID string, rows []cloud.CloudResource, self string) (held map[string]int, live map[liveCluster]bool, err error) {
	held, live, err = h.kamajiGPUsHeld(ctx, rows, self)
	if err != nil || h.metalNetwork == nil {
		return held, live, err
	}
	rented, err := h.metalNetwork.RentedGPUs(ctx, projectID)
	if err != nil {
		return nil, nil, err
	}
	for _, g := range rented {
		if !slices.ContainsFunc(rows, func(r cloud.CloudResource) bool {
			return r.Type == cloud.TypeBaremetalServer && r.ExternalID == g.LeaseID
		}) {
			held[g.Model] += g.Count
		}
	}
	return held, live, nil
}
