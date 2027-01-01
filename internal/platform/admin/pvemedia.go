package admin

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud/media"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// A pass applies only to the configuration it checked. An ordinary provider
// save cannot move an open offer to another storage or connection.
func mediaCheckInputChanged(was, now pgdoc.M) bool {
	a, _ := was["config"].(map[string]any)
	b, _ := now["config"].(map[string]any)
	for _, key := range []string{"media", "apiUrl", "apiUrls", "caCert", "fingerprint", "insecureTls", "tokenId", "metadata", "isoStorage", "importStorage", "backupStorage"} {
		if !reflect.DeepEqual(a[key], b[key]) {
			return true
		}
	}
	return !reflect.DeepEqual(was["secret"], now["secret"])
}

// pveMediaChecks is side-effect free when probe is false, including preview
// connection tests with unsaved credentials and calls by read-only operators.
func pveMediaChecks(ctx context.Context, c *pve.Client, es *externalservice.ExternalService, probe bool) []PVECheck {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	store, err := es.PVEMediaStore()
	if err != nil {
		return []PVECheck{{ID: "media-store", Status: checkFail, Message: err.Error()}}
	}
	var checks []PVECheck
	add := func(id, problem, passed string) {
		status := checkOK
		if problem != "" {
			status, passed = checkFail, problem
		}
		checks = append(checks, PVECheck{ID: id, Status: status, Message: passed})
	}
	add("media-store", c.MediaStoreProblem(ctx, store), "The customer ISO storage has its own configured directory.")
	cfg := es.PVEConfig()
	var kube, seed *pve.Client
	if k := es.PVEMediaFenceConfig(); k.Secret != "" {
		kube, _ = pve.New(k)
	}
	if cfg.SeedInventoryTokenID != "" || cfg.SeedInventorySecret != "" {
		cfg.TokenID, cfg.Secret = cfg.SeedInventoryTokenID, cfg.SeedInventorySecret
		if cfg.TokenID != "" && cfg.Secret != "" {
			seed, _ = pve.New(cfg)
		}
		if seed == nil {
			add("media-seed-token", "A configured seed inventory token could not be checked.", "")
		}
	}
	if err := c.MediaStorePrivileges(ctx, store, kube, seed); err != nil {
		add("media-privileges", err.Error(), "")
	} else {
		add("media-privileges", "", "The portal can manage this store. The Kubernetes token cannot see it and a seed inventory token cannot change it.")
	}
	nodes, err := c.MediaNodes(ctx, store)
	if err != nil {
		add("media-nodes", "Could not list Proxmox nodes.", "")
		return checks
	}
	var qualified, excluded []string
	for _, n := range nodes {
		if n.Problem != "" {
			excluded = append(excluded, fmt.Sprintf("%s: %s", n.Node, n.Problem))
		} else {
			qualified = append(qualified, n.Node)
		}
	}
	if len(qualified) == 0 {
		add("media-nodes", "No node qualifies for customer ISOs. "+strings.Join(excluded, "; "), "")
	} else {
		add("media-nodes", "", "Qualified nodes: "+strings.Join(qualified, ", ")+". "+strings.Join(excluded, "; "))
	}
	if probe && !slices.ContainsFunc(checks, func(c PVECheck) bool { return c.Status == checkFail }) {
		if err := c.ProbeMediaStore(ctx, qualified[0], store); err != nil {
			add("media-probe", err.Error(), "")
		} else {
			add("media-probe", "", "A synthetic ISO was uploaded, listed at its expected size and deleted.")
		}
	}
	return checks
}

func (h *Handler) mediaRecoveryProvider(w http.ResponseWriter, r *http.Request) *externalservice.ExternalService {
	w.Header().Set("Cache-Control", "no-store")
	rc := httpx.FromRequest(r)
	if rc == nil || rc.Sub == "" || rc.PAT || rc.SigV4KeyID != "" {
		httpx.WriteError(w, httpx.Forbidden("An operator session is required"))
		return nil
	}
	return h.mediaCatalogProvider(w, r, "admin:service:manage")
}

func (h *Handler) listMediaAttempts(w http.ResponseWriter, r *http.Request) {
	es := h.mediaRecoveryProvider(w, r)
	if es == nil {
		return
	}
	rows, err := h.mediaCatalog.List(r.Context(), pgdoc.M{"serviceId": es.ID, "state": pgdoc.M{"$in": []string{media.Checking, media.Deleting}}})
	if httpx.WriteError(w, err) {
		return
	}
	out := make([]pgdoc.M, 0, len(rows))
	for _, row := range rows {
		for _, a := range row.Attempts {
			up := pve.UPID(a.UPID)
			out = append(out, pgdoc.M{"id": row.ID, "projectId": row.ProjectID, "state": row.State, "attempt": a.Name,
				"clusterKey": row.ClusterKey, "backing": a.Backing, "node": a.Node, "storage": a.Storage,
				"startedAt": a.StartedAt, "sizeBytes": a.Size, "sha256": row.SHA256, "taskNodes": a.TaskNodes,
				"taskNode": up.Node(), "taskDigest": up.Digest()})
		}
	}
	httpx.OK(w, out)
}

func (h *Handler) resolveMediaAttempt(w http.ResponseWriter, r *http.Request) {
	es := h.mediaRecoveryProvider(w, r)
	if es == nil {
		return
	}
	if h.mediaRecovery == nil {
		httpx.Err(w, 503, 503, "ISO recovery unavailable")
		return
	}
	var in project.MediaResolution
	if !decodeStrictLimited(w, r, &in, 2048) {
		return
	}
	if in.Attempt == "" || in.ClusterKey == "" || in.Backing == "" || in.Outcome != "absent" && in.Outcome != "present" && in.Outcome != "gone" {
		httpx.WriteError(w, httpx.BadRequest("Provide the original attempt, clusterKey, backing and inspected outcome (present, absent or gone)"))
		return
	}
	in.Actor = httpx.FromRequest(r).Sub
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	id := chi.URLParam(r, "mediaId")
	state, err := h.mediaRecovery.ResolveMedia(ctx, es, id, in)
	switch {
	case errors.Is(err, media.ErrNotFound):
		err = httpx.NotFound("ISO attempt not found")
	case in.Outcome == "gone" && (errors.Is(err, media.ErrState) || errors.Is(err, media.ErrInUse)):
		err = httpx.NewError(409, 409, "The ISO operation is busy or has changed, or the original storage could not be confirmed lost")
	case errors.Is(err, media.ErrState):
		err = httpx.NewError(409, 409, "The copy is busy, has changed or could not be verified against the original site")
	}
	if httpx.WriteError(w, err) {
		return
	}
	audit.NoEvent(r.Context()) // the resolution and its audit are already committed
	httpx.OK(w, pgdoc.M{"id": id, "state": state})
}
