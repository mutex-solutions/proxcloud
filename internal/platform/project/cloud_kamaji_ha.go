package project

// cloud_kamaji_ha.go: three replicas of a cluster's hosted control plane. The clusters of a managed platform share one
// etcd, and three API servers on an etcd of one member stop with that member: there high availability is not offered,
// at create as for an existing cluster. How many members it has is what a platform run recorded; the run also writes on the
// provider that it makes no such cluster (config.cluster.haControlPlane false), and either of the two is enough.

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

const (
	haEtcdMembers = 3
	haNotOffered  = "High availability is not offered at this location yet: the store that its Kubernetes clusters share (etcd) does not have three members, so the API would still stop with one machine. Ask your platform operator."
	haEtcdUnknown = "The portal does not know how many members the store has that the Kubernetes clusters of this location share (etcd). With one member, the API still stops with one machine, also with three control plane replicas. Ask your platform operator."
)

var errHANotOffered = httpx.NewError(http.StatusConflict, http.StatusConflict, haNotOffered)

// kamajiHA says whether a cluster of provider es may have three control plane replicas (kubernetesHA in the project's
// service list). An unknown number of members is no refusal, but the message says what is not known.
func (h *Handler) kamajiHA(ctx context.Context, es *externalservice.ExternalService) map[string]any {
	if es.KamajiConfig().Defaults.NoHA {
		return map[string]any{"available": false, "message": haNotOffered}
	}
	members, err := h.esSvc.SharedEtcdMembers(ctx, es)
	if err != nil {
		slog.WarnContext(ctx, "kamaji: read the members of the shared etcd", "service", es.ID, "err", err)
	}
	switch {
	case members >= haEtcdMembers:
		return map[string]any{"available": true}
	case members > 0:
		return map[string]any{"available": false, "message": haNotOffered}
	}
	return map[string]any{"available": true, "message": haEtcdUnknown}
}

// kamajiSetHA serves SET_HA. No quota entry counts control planes: they run on the platform's machines, not as servers
// of the project, at create as here. Their price goes by cp_replicas, which the next read of the cluster stores.
func (h *Handler) kamajiSetHA(w http.ResponseWriter, r *http.Request, es *externalservice.ExternalService, ks *kamaji.Service, cr *cloud.CloudResource, data map[string]any) {
	if on, _ := data["ha"].(bool); !on {
		h.fail(w, httpx.BadRequest("ha must be true: high availability cannot be turned off again"))
		return
	}
	ha := h.kamajiHA(r.Context(), es)
	if ha["available"] != true {
		h.fail(w, errHANotOffered)
		return
	}
	if err := ks.PatchClusterValues(r.Context(), cr.ExternalID, kamaji.SetHA); err != nil {
		h.fail(w, err)
		return
	}
	out := map[string]any{"result": "UPDATING"}
	if msg, unknown := ha["message"]; unknown {
		out["warning"] = msg
	}
	httpx.OK(w, out)
}
