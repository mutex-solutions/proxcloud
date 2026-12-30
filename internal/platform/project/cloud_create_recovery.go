package project

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

type createAttemptKey struct{}

// One request, including its detached provider context. No request data or
// error text is persisted, only provider-issued identifiers where available.
type createAttempt struct {
	dispatched                  bool
	serviceID, kind, externalID string
	keyID, attemptID            string
	queued                      bool
}

// The server's BUILD row, job and create receipt must survive the same crash.
// The deferred response recorder cannot overwrite an already settled attempt.
func (h *Handler) bindQueuedCreate(ctx context.Context, row *cloud.CloudResource, jobID string, now time.Time) error {
	a, _ := ctx.Value(createAttemptKey{}).(*createAttempt)
	if a == nil || a.keyID == "" {
		return nil
	}
	ok, err := h.idempotency.SetFieldsOne(ctx, pgdoc.M{"_id": a.keyID, "attemptId": a.attemptID, "projectId": row.ProjectID, "state": idempotencyStateRunning},
		pgdoc.M{"resourceId": row.ID, "resourceType": row.Type, "actualServiceId": row.ServiceID, "jobId": jobID, "status": http.StatusAccepted,
			"state": idempotencyStateDone, "expiresAt": now.Add(idempotencyKept)}, nil)
	if err != nil {
		return err
	}
	if !ok {
		return httpx.NewError(409, 409, "The original create attempt is no longer available")
	}
	return nil
}

func markCreateDispatch(ctx context.Context, serviceID, kind, externalID string) {
	if a, _ := ctx.Value(createAttemptKey{}).(*createAttempt); a != nil {
		a.dispatched, a.serviceID, a.kind, a.externalID = true, serviceID, kind, externalID
	}
}

// A nil patch releases a known pre-dispatch refusal. No transport header,
// status code or response text establishes that a dispatched write was inert.
func settleCreate(projectID string, status int, answer []byte, attempt *createAttempt, now time.Time) pgdoc.M {
	if status >= 400 && attempt != nil && !attempt.dispatched {
		return nil
	}
	patch := pgdoc.M{"state": idempotencyStateUncertain}
	if attempt != nil && attempt.externalID != "" {
		patch["externalId"], patch["actualServiceId"], patch["resourceType"] = attempt.externalID, attempt.serviceID, attempt.kind
	}
	if status < 200 || status >= 300 {
		return patch
	}
	var env struct {
		Data struct {
			ID         string `json:"id"`
			ProjectID  string `json:"projectId"`
			ServiceID  string `json:"serviceId"`
			ExternalID string `json:"externalId"`
			Type       string `json:"type"`
			Data       struct {
				JobID    string `json:"jobId"`
				Database struct {
					Status string `json:"status"`
				} `json:"database"`
				Cluster struct {
					Status string `json:"status"`
				} `json:"cluster"`
			} `json:"data"`
		} `json:"data"`
	}
	if json.Unmarshal(answer, &env) != nil {
		return patch
	}
	row := env.Data
	if row.ProjectID != projectID && !(row.ProjectID == "" && row.Type == cloud.TypeKeypair) {
		return patch
	}
	if row.ProjectID == projectID && row.ServiceID != "" && row.Type != "" {
		patch["actualServiceId"], patch["resourceType"] = row.ServiceID, row.Type
		// A slot or display name is not an external ID. Never infer it from data.
		if row.ExternalID != "" && (row.Type == cloud.TypeVolume || row.Type == cloud.TypeNetwork || row.Type == cloud.TypeDatabaseCluster || row.Type == cloud.TypeKubernetesCluster || row.Type == cloud.TypeSecurityGroup) {
			patch["externalId"] = row.ExternalID
		}
	}
	if row.ID == "" {
		return patch
	}
	patch["resourceId"], patch["status"] = row.ID, status
	if row.Type == cloud.TypeDatabaseCluster && row.Data.Database.Status == "CREATE_UNCONFIRMED" || row.Type == cloud.TypeKubernetesCluster && row.Data.Cluster.Status == "CREATE_UNCONFIRMED" {
		return patch
	}
	patch["state"], patch["expiresAt"] = idempotencyStateDone, now.Add(idempotencyKept)
	if row.Type == cloud.TypeServer && row.Data.JobID != "" {
		patch["jobId"] = row.Data.JobID
	}
	return patch
}

func (d idempotencyDoc) createState(now time.Time) string {
	switch d.State {
	case idempotencyStateRunning:
		if !d.CreatedAt.IsZero() && now.Before(d.CreatedAt.Add(idempotencyRunning)) {
			return idempotencyStateRunning
		}
	case idempotencyStateDone:
		if d.ResourceID != "" && d.Status >= 200 && d.Status < 300 && !d.ExpiresAt.IsZero() && now.Before(d.ExpiresAt) {
			return idempotencyStateDone
		}
	}
	return idempotencyStateUncertain
}

func createKeyFromPath(r *http.Request) (string, bool) {
	_, segment, ok := strings.Cut(r.URL.EscapedPath(), "/cloud/creates/")
	key, err := url.PathUnescape(segment)
	return key, ok && err == nil && validIdempotencyKey(key)
}

// The read endpoint intentionally returns neither row data, job details,
// request fingerprints nor stored credentials. Resolve the row via cloudGet.
type createLookup struct {
	State      string `json:"state"`
	ResourceID string `json:"resourceId,omitempty"`
	ExternalID string `json:"externalId,omitempty"`
	ServiceID  string `json:"serviceId,omitempty"`
	Type       string `json:"type,omitempty"`
}

func lookupCreate(ctx context.Context, projectID, id string, now time.Time,
	get func(context.Context, string, any) (bool, error), find func(context.Context, string) (*cloud.CloudResource, error)) (createLookup, error) {
	var d idempotencyDoc
	found, err := get(ctx, id, &d)
	if err != nil {
		return createLookup{}, err
	}
	if !found {
		return createLookup{State: "FREE"}, nil
	}
	hold := createLookup{State: idempotencyStateUncertain}
	if d.ID != id || d.ProjectID != projectID || d.ResourceType == cloud.TypeKeypair {
		return hold, nil
	}
	state := d.createState(now)
	if state == idempotencyStateRunning {
		return createLookup{State: state}, nil
	}
	if d.ResourceID == "" {
		if d.ExternalID != "" && d.ActualServiceID != "" && d.ResourceType != "" {
			hold.ExternalID, hold.ServiceID, hold.Type = d.ExternalID, d.ActualServiceID, d.ResourceType
		}
		return hold, nil
	}
	row, err := find(ctx, d.ResourceID)
	if err != nil {
		return createLookup{}, err
	}
	if row == nil || row.ID != d.ResourceID || row.ProjectID != projectID || row.Type == cloud.TypeKeypair || row.ServiceID == "" ||
		d.ActualServiceID != "" && d.ActualServiceID != row.ServiceID || d.ResourceType != "" && d.ResourceType != row.Type {
		return hold, nil
	}
	return createLookup{State: state, ResourceID: row.ID, ServiceID: row.ServiceID, Type: row.Type, ExternalID: d.ExternalID}, nil
}

func (h *Handler) cloudCreateLookup(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	u, ok := h.principal(w, r)
	if !ok {
		return
	}
	p, ok := h.project(w, r, u, rbac.ProjectCloudResourceRead)
	if !ok {
		return
	}
	// chi may use URL.RawPath or URL.Path. Decode exactly once from the
	// original escaped segment so literal '%' and escaped '/' keys agree.
	key, valid := createKeyFromPath(r)
	if !valid || chi.URLParam(r, "key") == "" {
		h.fail(w, httpx.BadRequest("Invalid create key"))
		return
	}
	caller := httpx.RC(r.Context())
	if caller == nil || caller.Sub == "" || h.idempotency == nil || h.cloud == nil {
		httpx.Err(w, 503, 503, "Create recovery is unavailable")
		return
	}
	answer, err := lookupCreate(r.Context(), p.ID, idempotencyID(p.ID, caller, key), time.Now().UTC(), h.idempotency.Get, h.cloud.FindByID)
	if err != nil {
		h.fail(w, err)
		return
	}
	if answer.State == idempotencyStateRunning {
		w.Header().Set("Retry-After", "10")
	}
	httpx.OK(w, answer)
}
