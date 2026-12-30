package project

// cloud_idempotency.go — the Idempotency-Key of POST /project/{id}/cloud.
//
// A create is not safe to repeat: a client whose connection dropped does not know whether its server exists, and a
// retry made a second one. A request that carries an Idempotency-Key is remembered per project and caller (the
// token's issuer and subject: two members of a project never share a key, nor the keypair one of them made):
//   - while the first request with the key still runs, a second one is answered 409, never a second create;
//   - once it succeeded, a request with the same key, body and provider is answered with the resource it made,
//     as it is now, and the status of the first answer (header Idempotency-Replayed: true);
//   - the same key with another body or provider is answered 422;
//   - a known pre-effect refusal frees the key. A lost response, interrupted
//     dispatch or success without a row does not establish that nothing was made.
//
// What is kept is the key's hash, an HMAC of the body, the requested provider, the status and the id of the row:
// never the body or the answer, which may hold a secret. The HMAC key derives from the platform's encryption key.
// A plain body hash would let whoever reads the table test guesses of a server's adminPass. A replay answers the
// row, and a secret that a create shows once is not shown again.

import (
	"bytes"
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

const (
	// IdempotencyKeyHeader is the request header that names a create.
	IdempotencyKeyHeader = "Idempotency-Key"
	// IdempotencyReplayedHeader marks an answer that repeats an earlier request's.
	IdempotencyReplayedHeader = "Idempotency-Replayed"

	idempotencyKeyMax = 255
	// The observation deadline changes IN_PROGRESS to UNCERTAIN, never FREE.
	idempotencyRunning = 30 * time.Minute
	// idempotencyKept is how long a finished create's key answers with its resource.
	idempotencyKept = 24 * time.Hour

	idempotencyStateRunning   = "IN_PROGRESS"
	idempotencyStateDone      = "DONE"
	idempotencyStateUncertain = "UNCERTAIN"
)

// idempotencyDoc is one remembered create (collection cloudIdempotency). Its id is the hash of project, caller and
// key, so the primary key is the guard: of two requests with one key, one insert wins.
type idempotencyDoc struct {
	ID              string    `json:"id"`
	ProjectID       string    `json:"projectId"`
	RequestHash     string    `json:"requestHash"`
	ServiceID       *string   `json:"serviceId,omitempty"` // nil on old records; "" when the request used the default
	State           string    `json:"state"`
	Status          int       `json:"status,omitempty"`
	ResourceID      string    `json:"resourceId,omitempty"`
	JobID           string    `json:"jobId,omitempty"` // the job that builds the resource (a server create's 202)
	CreatedAt       time.Time `json:"createdAt"`
	ExpiresAt       time.Time `json:"expiresAt,omitzero"` // no expiry for an unresolved operation
	AttemptID       string    `json:"attemptId,omitempty"`
	ExternalID      string    `json:"externalId,omitempty"`
	ActualServiceID string    `json:"actualServiceId,omitempty"`
	ResourceType    string    `json:"resourceType,omitempty"`
}

// SetIdempotency wires the store of remembered creates (nil = the header is ignored) and the platform's encryption
// key, from which the key of the bodies' HMAC is derived (its own label: the HMAC never equals another use's key).
func (h *Handler) SetIdempotency(s *pgdoc.Store, platformKey string) {
	h.idempotency = s
	m := hmac.New(sha256.New, []byte(platformKey))
	m.Write([]byte("proxcloud/cloud-idempotency/v1/request"))
	h.idempotencyMAC = m.Sum(nil)
}

func idempotencyID(projectID string, caller *httpx.RequestContext, key string) string {
	sum := sha256.Sum256([]byte(projectID + "\x00" + caller.Issuer + "\x00" + caller.Sub + "\x00" + key))
	return hex.EncodeToString(sum[:])
}

func validIdempotencyKey(key string) bool {
	if key == "" || len(key) > idempotencyKeyMax {
		return false
	}
	for i := 0; i < len(key); i++ {
		if key[i] <= ' ' || key[i] > '~' {
			return false
		}
	}
	return true
}

// idempotentCreate is the gate of a create that carries an Idempotency-Key. handled says the request was answered
// here (a replay or a refusal). Otherwise the create runs, and the caller calls finish with what it answered.
func (h *Handler) idempotentCreate(w http.ResponseWriter, r *http.Request, proj *Project, body []byte) (finish func(status int, answer []byte), handled bool) {
	nothing := func(int, []byte) {}
	key := r.Header.Get(IdempotencyKeyHeader)
	caller := httpx.RC(r.Context())
	if len(r.Header.Values(IdempotencyKeyHeader)) == 0 {
		return nothing, false
	}
	if len(r.Header.Values(IdempotencyKeyHeader)) != 1 || !validIdempotencyKey(key) {
		h.fail(w, httpx.BadRequest("Idempotency-Key must be 1 to "+strconv.Itoa(idempotencyKeyMax)+" printable ASCII characters without spaces"))
		return nothing, true
	}
	if h.idempotency == nil || caller == nil || caller.Sub == "" {
		httpx.Err(w, http.StatusServiceUnavailable, http.StatusServiceUnavailable, "Create recovery is unavailable")
		return nothing, true
	}
	ctx := r.Context()
	now := time.Now().UTC()
	mac := hmac.New(sha256.New, h.idempotencyMAC)
	mac.Write(body)
	serviceID := cmp.Or(r.Header.Get("x-service-id"), r.URL.Query().Get("serviceId"))
	doc := idempotencyDoc{
		ID: idempotencyID(proj.ID, caller, key), ProjectID: proj.ID,
		RequestHash: hex.EncodeToString(mac.Sum(nil)), ServiceID: &serviceID,
		State: idempotencyStateRunning, CreatedAt: now, AttemptID: pgdoc.NewID(),
	}
	// Keys that ran out are dropped as the project's next keyed create comes by.
	if _, err := h.idempotency.DeleteMany(ctx, pgdoc.M{"projectId": proj.ID, "state": idempotencyStateDone, "expiresAt": pgdoc.M{"$lt": now}}); err != nil {
		slog.Warn("idempotency: drop keys that ran out", "project", proj.ID, "err", err)
	}
	_, err := h.idempotency.InsertOne(ctx, doc)
	if err != nil && !pgdoc.IsDup(err) {
		// The key cannot be remembered: refusing is the safe answer to a client that asked for exactly-once.
		slog.Error("idempotency: remember a create", "project", proj.ID, "err", err)
		httpx.Err(w, http.StatusServiceUnavailable, http.StatusServiceUnavailable, "The request could not be recorded for its Idempotency-Key. Try again")
		return nothing, true
	}
	if err != nil {
		var seen idempotencyDoc
		found, gerr := h.idempotency.Get(ctx, doc.ID, &seen)
		if gerr != nil || !found {
			// It ran out or failed between the two statements: the client's retry takes it.
			w.Header().Set("Retry-After", "1")
			h.fail(w, httpx.NewError(http.StatusConflict, http.StatusConflict, "A request with this Idempotency-Key just ended. Try again"))
			return nothing, true
		}
		switch {
		case seen.RequestHash != doc.RequestHash || (seen.ServiceID != nil && *seen.ServiceID != serviceID):
			h.fail(w, httpx.NewError(http.StatusUnprocessableEntity, http.StatusUnprocessableEntity, "This Idempotency-Key was used with a different request"))
		case seen.createState(now) == idempotencyStateUncertain:
			h.fail(w, httpx.NewError(http.StatusConflict, http.StatusConflict, "The create result is uncertain. Check its key and reconcile before creating again"))
		case seen.State != idempotencyStateDone:
			w.Header().Set("Retry-After", "10")
			h.fail(w, httpx.NewError(http.StatusConflict, http.StatusConflict, "A request with this Idempotency-Key is still in progress"))
		default:
			h.replayCreate(w, r, proj, &seen)
		}
		return nothing, true
	}
	attempt, _ := ctx.Value(createAttemptKey{}).(*createAttempt)
	if attempt != nil {
		attempt.keyID, attempt.attemptID = doc.ID, doc.AttemptID
	}
	return func(status int, answer []byte) {
		if attempt != nil && attempt.queued {
			return
		}
		// The request's context may be over (the client hung up while the server was built); the key must still
		// be settled, or the retry is told "in progress" for half an hour.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		set := settleCreate(proj.ID, status, answer, attempt, w.Header().Get("Retry-After"), time.Now().UTC())
		match := pgdoc.M{"_id": doc.ID, "attemptId": doc.AttemptID, "state": idempotencyStateRunning}
		if set == nil {
			if _, err := h.idempotency.DeleteOne(ctx, match); err != nil {
				slog.Warn("idempotency: free the key of a create that made nothing", "project", proj.ID, "err", err)
			}
			return
		}
		if changed, err := h.idempotency.SetFieldsOne(ctx, match, set, nil); err != nil || !changed {
			slog.Error("idempotency: could not settle original create attempt", "project", proj.ID, "err", err)
			return
		}
		id, _ := set["resourceId"].(string)
		jobID, _ := set["jobId"].(string)
		// A server's build may have failed before this record named its job: the job then freed no key. Its row
		// already shows it (the job writes the row before it frees keys), so the key is freed here.
		if jobID != "" {
			if row, err := h.cloud.FindByID(ctx, id); err == nil && row != nil && row.PendingCreate() && serverCreateFailedRow(row) && row.Data["createUncertain"] != true {
				if _, err := h.idempotency.DeleteOne(ctx, pgdoc.M{"_id": doc.ID, "attemptId": doc.AttemptID, "jobId": jobID, "state": idempotencyStateDone}); err != nil {
					slog.Warn("idempotency: free the key of a server whose build failed", "project", proj.ID, "err", err)
				}
			}
		}
	}, false
}

// createdResourceID reads the row id out of a create's answer ({"data": {"id": ...}}), and the id of the job that
// builds it, when a job does ({"data": {"data": {"jobId": ...}}}).
func createdResourceID(answer []byte) (id, jobID string) {
	var env struct {
		Data struct {
			ID   string `json:"id"`
			Data struct {
				JobID string `json:"jobId"`
			} `json:"data"`
		} `json:"data"`
	}
	if json.NewDecoder(bytes.NewReader(answer)).Decode(&env) != nil {
		return "", ""
	}
	return env.Data.ID, env.Data.Data.JobID
}

// replayCreate answers a repeated create with the resource the first one made, as it is now.
func (h *Handler) replayCreate(w http.ResponseWriter, r *http.Request, proj *Project, seen *idempotencyDoc) {
	row, err := h.cloud.FindByID(r.Context(), seen.ResourceID)
	if err != nil {
		h.fail(w, err)
		return
	}
	// A row of another project cannot be reached through this project's key; a user-scoped row (a keypair) has no
	// project and was made by this caller's request to this one (the key is the caller's).
	if row == nil || (row.ProjectID != "" && row.ProjectID != proj.ID) {
		h.fail(w, httpx.NewError(http.StatusConflict, http.StatusConflict, "The request with this Idempotency-Key was completed and the resource it created no longer exists"))
		return
	}
	w.Header().Set(IdempotencyReplayedHeader, "true")
	httpx.Raw(w, seen.Status, httpx.Response[cloud.CloudResource]{Data: row})
}
