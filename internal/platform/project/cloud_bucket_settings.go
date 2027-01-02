package project

// cloud_bucket_settings.go — the bucket configuration + S3-key surface of the object-store providers.
//
// Bucket configuration rides on the existing cloud-action endpoint
// (POST /project/{id}/cloud/{resourceId}/action) because every one of these acts on a BUCKET resource and
// must therefore run against the service that bucket actually lives on (cloudAction rebinds svcID to
// cr.ServiceID). A backend without the feature gets a 400 (client.ObjectCaps).
//
// S3 keys are project-scoped (not bucket-scoped) — RGW attaches keys to USERS, and a bucket grants access
// to a principal — so they get their own REST endpoints.

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/netip"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/cephcred"
	"github.com/mutex-solutions/proxcloud/internal/cloud/client"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

var bucketNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)

// bucketNameErr refuses a name the S3 backends refuse, with what to fix: their own 400 reached the tenant as a 500.
func bucketNameErr(name string) *httpx.HTTPError {
	if _, err := netip.ParseAddr(name); err == nil || !bucketNameRe.MatchString(name) || strings.Contains(name, "..") {
		return httpx.BadRequest("A bucket name uses 3 to 63 lowercase letters, digits, dots and hyphens, starts and ends with a letter or digit, and is not an IP address")
	}
	return nil
}

// objectNameErr refuses a name that S3 or RustFS does not take, for everything but a delete.
// Anything else, also spaces, a plus sign and letters of any script, is a name.
func objectNameErr(name string) *httpx.HTTPError {
	dots := func(part string) bool { return part == "." || part == ".." }
	switch {
	case name == "" || len(name) > 1024:
		return httpx.BadRequest("An object name must have 1 to 1024 bytes")
	case !utf8.ValidString(name) || strings.ContainsFunc(name, unicode.IsControl):
		return httpx.BadRequest("An object name must be UTF-8 text without line breaks or other control characters")
	case slices.ContainsFunc(strings.Split(name, "/"), dots):
		return httpx.BadRequest(`An object name must not have "." or ".." between slashes`)
	}
	return nil
}

// grantPermissionErr refuses a grant level the backends do not know: it reached the tenant as a 500.
func grantPermissionErr(p string) *httpx.HTTPError {
	switch client.BucketPermission(p) {
	case client.PermissionRead, client.PermissionReadWrite, client.PermissionFull:
		return nil
	}
	return httpx.BadRequest("permission must be READ, READ_WRITE or FULL")
}

// decodeInto re-decodes a free-form action `data` map into a typed request struct.
func decodeInto(data map[string]any, out any) error {
	raw, err := json.Marshal(data)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, out)
}

// failBucketFeature maps the S3-only sentinel to a 400 (asking a non-S3 bucket for it is a client mistake),
// a bad object-lock mode or quota to a 400 too, and what the store itself refused to its 4xx (client.StoreRefusal).
func (h *Handler) failBucketFeature(w http.ResponseWriter, err error) {
	if errors.Is(err, client.ErrBucketFeatureUnsupported) {
		h.fail(w, httpx.BadRequest("This object storage does not offer this setting"))
		return
	}
	if errors.Is(err, client.ErrBucketQuotaIncrease) {
		h.fail(w, errLocationOff)
		return
	}
	if errors.Is(err, client.ErrProjectQuotaExceeded) {
		h.fail(w, httpx.NewError(http.StatusConflict, http.StatusConflict, err.Error()))
		return
	}
	if errors.Is(err, client.ErrObjectStoreBusy) {
		h.fail(w, httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable, client.ErrObjectStoreBusy.Error()).WithCause(err))
		return
	}
	// A malformed hand-edited policy is the CALLER's mistake — surface the parse detail as a 400 so the
	// UI shows why, instead of a 500 (or worse, the old silent "saved nothing" success).
	if errors.Is(err, client.ErrInvalidBucketPolicy) || errors.Is(err, client.ErrInvalidBucketSetting) {
		h.fail(w, httpx.BadRequest(err.Error()))
		return
	}
	if errors.Is(err, client.ErrBucketStillPublic) {
		h.fail(w, httpx.NewError(http.StatusConflict, http.StatusConflict, err.Error()))
		return
	}
	if errors.Is(err, client.ErrKeyUnsure) {
		h.fail(w, httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable,
			"The rotation did not finish, and the old S3 key may have stopped working. Rotate the key once more").WithCause(err))
		return
	}
	if status, msg := client.StoreRefusal(err); status != 0 {
		h.fail(w, httpx.NewError(status, status, msg).WithCause(err))
		return
	}
	h.fail(w, err)
}

// answerBucketAccess answers who can use the bucket without a key.
func (h *Handler) answerBucketAccess(w http.ResponseWriter, r *http.Request, cc *client.Client, bucket string) {
	access, err := cc.BucketAccess(r.Context(), bucket)
	if err != nil {
		h.fail(w, httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable,
			"The object store did not say who can use this bucket without a key. Try again").WithCause(err))
		return
	}
	httpx.OK(w, map[string]any{"result": access.Public(), "access": access})
}

// bucketSettingsAction handles the BUCKET configuration actions. Returns handled=false when `action` is not
// one of them, so cloudAction can fall through to its own dispatch.
func (h *Handler) bucketSettingsAction(w http.ResponseWriter, r *http.Request, proj *Project, svcID, externalID, action string, data map[string]any) bool {
	needClient := func() (*client.Client, bool) {
		cc, ok := h.tryTenantClient(r.Context(), proj, svcID)
		if !ok {
			httpx.Err(w, http.StatusServiceUnavailable, http.StatusServiceUnavailable, "cloud client not ready")
			return nil, false
		}
		return cc, true
	}
	ctx := r.Context()

	switch action {
	case "GET_SETTINGS":
		cc, ok := needClient()
		if !ok {
			return true
		}
		s, err := cc.GetBucketSettings(ctx, externalID)
		if err != nil {
			h.failBucketFeature(w, err)
			return true
		}
		httpx.OK(w, map[string]any{"result": s})
		return true

	case "SET_VERSIONING":
		var req struct {
			Enabled bool `json:"enabled"`
		}
		if err := decodeInto(data, &req); err != nil {
			h.fail(w, httpx.BadRequest("invalid request body"))
			return true
		}
		cc, ok := needClient()
		if !ok {
			return true
		}
		if err := cc.SetBucketVersioning(ctx, externalID, req.Enabled); err != nil {
			h.failBucketFeature(w, err)
			return true
		}
		return h.bucketSettingsOK(w, r, proj, cc, externalID)

	case "SET_OBJECT_LOCK":
		// Default retention on a bucket that was CREATED with object lock. COMPLIANCE is refused by the
		// client (it would make the project undeletable).
		var req struct {
			Mode string `json:"mode"`
			Days int32  `json:"days"`
		}
		if err := decodeInto(data, &req); err != nil {
			h.fail(w, httpx.BadRequest("invalid request body"))
			return true
		}
		cc, ok := needClient()
		if !ok {
			return true
		}
		if err := cc.SetObjectLockDefaults(ctx, externalID, req.Mode, req.Days); err != nil {
			h.failBucketFeature(w, err)
			return true
		}
		return h.bucketSettingsOK(w, r, proj, cc, externalID)

	case "SET_QUOTA":
		var req struct {
			MaxSizeBytes int64 `json:"maxSizeBytes"`
			MaxObjects   int64 `json:"maxObjects"`
			Enabled      bool  `json:"enabled"`
		}
		if err := decodeInto(data, &req); err != nil {
			msg := "invalid request body"
			if bad, ok := errors.AsType[*json.UnmarshalTypeError](err); ok && bad.Type.Kind() == reflect.Int64 {
				msg = bad.Field + " must be a whole number"
			}
			h.fail(w, httpx.BadRequest(msg))
			return true
		}
		cc, ok := needClient()
		if !ok {
			return true
		}
		if err := cc.SetBucketQuota(ctx, externalID, req.MaxSizeBytes, req.MaxObjects, req.Enabled); err != nil {
			h.failBucketFeature(w, err)
			return true
		}
		return h.bucketSettingsOK(w, r, proj, cc, externalID)

	case "SET_LIFECYCLE":
		var req struct {
			Rules []client.LifecycleRule `json:"rules"`
		}
		if err := decodeInto(data, &req); err != nil {
			h.fail(w, httpx.BadRequest("invalid request body"))
			return true
		}
		cc, ok := needClient()
		if !ok {
			return true
		}
		if err := cc.SetBucketLifecycle(ctx, externalID, req.Rules); err != nil {
			h.failBucketFeature(w, err)
			return true
		}
		return h.bucketSettingsOK(w, r, proj, cc, externalID)

	case "SET_CORS":
		var req struct {
			Rules []client.CORSRule `json:"rules"`
		}
		if err := decodeInto(data, &req); err != nil {
			h.fail(w, httpx.BadRequest("invalid request body"))
			return true
		}
		cc, ok := needClient()
		if !ok {
			return true
		}
		if err := cc.SetBucketCORS(ctx, externalID, req.Rules); err != nil {
			h.failBucketFeature(w, err)
			return true
		}
		return h.bucketSettingsOK(w, r, proj, cc, externalID)

	case "SET_TAGS":
		var req struct {
			Tags map[string]string `json:"tags"`
		}
		if err := decodeInto(data, &req); err != nil {
			h.fail(w, httpx.BadRequest("invalid request body"))
			return true
		}
		cc, ok := needClient()
		if !ok {
			return true
		}
		if err := cc.SetBucketTags(ctx, externalID, req.Tags); err != nil {
			h.failBucketFeature(w, err)
			return true
		}
		return h.bucketSettingsOK(w, r, proj, cc, externalID)

	case "GET_POLICY":
		cc, ok := needClient()
		if !ok {
			return true
		}
		pol, err := cc.GetBucketPolicyJSON(ctx, externalID)
		if err != nil {
			h.failBucketFeature(w, err)
			return true
		}
		httpx.OK(w, map[string]any{"result": map[string]any{"policyJson": pol}})
		return true

	case "SET_POLICY":
		// Raw policy passthrough. ProxCloud-managed statements (website public-read, per-key grants) are
		// preserved regardless of what the caller sends — see client.SetBucketPolicyJSON.
		var req struct {
			PolicyJSON string `json:"policyJson"`
		}
		if err := decodeInto(data, &req); err != nil {
			h.fail(w, httpx.BadRequest("invalid request body"))
			return true
		}
		cc, ok := needClient()
		if !ok {
			return true
		}
		if err := cc.SetBucketPolicyJSON(ctx, externalID, req.PolicyJSON); err != nil {
			h.failBucketFeature(w, err)
			return true
		}
		return h.bucketSettingsOK(w, r, proj, cc, externalID)

	case "GRANT_KEY", "REVOKE_KEY":
		// Granting/revoking a key's access to a bucket IS credential-access management — require the same
		// api_access permission as the key routes (F2), even though the enclosing cloud action only needs
		// manage. Everything else on this dispatch (versioning, quota, lifecycle, …) stays manage-level.
		if err := h.policy.RequireProjectPermission(ctx, httpx.RC(ctx).Sub, proj, rbac.ProjectCloudResourceAPIAcc); err != nil {
			h.fail(w, err)
			return true
		}
		var req struct {
			KeyID      string `json:"keyId"`
			Permission string `json:"permission"`
		}
		if err := decodeInto(data, &req); err != nil {
			h.fail(w, httpx.BadRequest("invalid request body"))
			return true
		}
		if action == "GRANT_KEY" {
			if herr := grantPermissionErr(req.Permission); herr != nil {
				h.fail(w, herr)
				return true
			}
		}
		if h.cephKeys == nil {
			httpx.Err(w, http.StatusServiceUnavailable, http.StatusServiceUnavailable, "s3 keys not configured")
			return true
		}
		// Ownership: the key must belong to THIS project on THIS service.
		key, err := h.cephKeys.GetOwned(ctx, req.KeyID, proj.ID, svcID)
		if err != nil {
			h.fail(w, err)
			return true
		}
		if key == nil {
			h.fail(w, httpx.NotFound("S3 key not found"))
			return true
		}
		cc, ok := needClient()
		if !ok {
			return true
		}
		if action == "REVOKE_KEY" {
			err = cc.RevokeBucketAccess(ctx, externalID, key.RGWUID)
		} else {
			err = cc.GrantBucketAccess(ctx, externalID, key.RGWUID, client.BucketPermission(req.Permission))
		}
		if err != nil {
			h.failBucketFeature(w, err)
			return true
		}
		return h.bucketSettingsOK(w, r, proj, cc, externalID)
	}
	return false
}

// bucketSettingsOK re-reads and returns the full settings so the UI always renders live state.
func (h *Handler) bucketSettingsOK(w http.ResponseWriter, r *http.Request, proj *Project, cc *client.Client, bucket string) bool {
	s, err := cc.GetBucketSettings(r.Context(), bucket)
	if err != nil {
		h.failBucketFeature(w, err)
		return true
	}
	httpx.OK(w, map[string]any{"result": s})
	return true
}

// --- project-scoped S3 keys ---

// s3KeyDTO never leaks the secret except on the create response and the explicit credentials read.
// Warning is set only by rotate when the NEW key works but the old one could not be retired.
type s3KeyDTO struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	RGWUID    string `json:"rgwUid"`
	AccessKey string `json:"accessKey"`
	SecretKey string `json:"secretKey,omitempty"`
	CreatedAt any    `json:"createdAt,omitempty"`
	Warning   string `json:"warning,omitempty"`
}

// cephServiceOfProject resolves the project's ceph-s3 service for the S3-key endpoints.
//
// It must NOT go through resolveServiceID: that helper deliberately prefers a Proxmox service for the
// unheadered case (ceph serves object-store only), so on the normal side-by-side setup it would hand back
// the Proxmox service and these endpoints would 400 "not an S3 service". Instead: honour an explicit
// x-service-id when it names a ceph service the project is attached to, otherwise pick the project's
// ceph-s3 service. An x-service-id the project is not attached to is refused (#215): with two object
// stores, falling back would hand out the keys of the other one.
func (h *Handler) cephServiceOfProject(w http.ResponseWriter, r *http.Request, p *Project, newKey bool) (*client.Client, string, bool) {
	// Unlike namedService, the S3 routes treat an empty serviceId as no choice.
	explicit := ""
	for _, id := range []string{r.Header.Get("x-service-id"), r.URL.Query().Get("serviceId")} {
		if id == "" {
			continue
		}
		if !p.HasService(id) {
			h.fail(w, errNotAttached(id))
			return nil, "", false
		}
		if explicit == "" {
			explicit = id
		}
	}
	for _, id := range append([]string{explicit}, p.ServiceIDs()...) {
		if id == "" {
			continue
		}
		es, err := h.esSvc.Get(r.Context(), id)
		if err != nil || !es.IsObjectStore() {
			continue
		}
		if newKey {
			if err := requireOffer(es, ""); err != nil {
				h.fail(w, err)
				return nil, "", false
			}
		}
		cc, err := h.cephClientForProject(r.Context(), es, p, cmp.Or(p.ServiceRegion(id), h.defaultRegion))
		if err != nil {
			httpx.Err(w, http.StatusServiceUnavailable, http.StatusServiceUnavailable, "cloud client not ready")
			return nil, "", false
		}
		return cc, id, true
	}
	h.fail(w, httpx.BadRequest("Project has no object storage service"))
	return nil, "", false
}

// s3Credentials handles GET /project/{id}/s3-credentials → the project's OWN S3 keys + endpoints, i.e. the
// credentials the customer points aws-cli at. Gated on project:cloud_resource:api_access — the credentials
// gate, deliberately NOT :manage (F2) — even though it returns a secret key.
func (h *Handler) s3Credentials(w http.ResponseWriter, r *http.Request) {
	u, ok := h.principal(w, r)
	if !ok {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	proj, ok := h.project(w, r, u, rbac.ProjectCloudResourceAPIAcc) // credentials → api_access, not manage (F2)
	if !ok {
		return
	}
	// The key is the teardown's from here on (closeS3Keys). In the grace time before it the customer still saves their data.
	if proj.Status == StatusDeleteInProgress || proj.Status == StatusDeleted {
		h.fail(w, ErrProjectDeleting)
		return
	}
	cc, svcID, ok := h.cephServiceOfProject(w, r, proj, false)
	if !ok {
		return
	}
	if h.cephCreds == nil {
		httpx.Err(w, http.StatusServiceUnavailable, http.StatusServiceUnavailable, "ceph credentials not configured")
		return
	}
	cred, err := h.cephCreds.Get(r.Context(), proj.ID, svcID)
	if err != nil || cred == nil {
		h.fail(w, httpx.NotFound("Project is not provisioned on the object storage service"))
		return
	}
	s3Endpoint, websiteEndpoint, region := cc.Endpoints()
	h.projectAudit(u, proj, "CLOUD_RESOURCE_ACTION")
	httpx.OK(w, map[string]any{
		"accessKey": cred.AccessKey, "secretKey": cred.SecretKey, "rgwUid": cred.RGWUID,
		"s3Endpoint": s3Endpoint, "websiteEndpoint": websiteEndpoint, "region": region,
	})
}

// s3KeyList handles GET /project/{id}/s3-keys → the project's EXTRA keys (secrets included: the customer
// owns them, and the gate is project:cloud_resource:api_access, same as s3Credentials). ?secrets=false leaves the
// secrets out, for a caller that only needs the ids: the MCP tool list_s3_keys, whose answer lands in a conversation.
// Only an answer with a secret in it is in the audit log.
func (h *Handler) s3KeyList(w http.ResponseWriter, r *http.Request) {
	u, ok := h.principal(w, r)
	if !ok {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	proj, ok := h.project(w, r, u, rbac.ProjectCloudResourceAPIAcc) // credentials → api_access, not manage (F2)
	if !ok {
		return
	}
	_, svcID, ok := h.cephServiceOfProject(w, r, proj, false)
	if !ok {
		return
	}
	if h.cephKeys == nil {
		httpx.List(w, r, []any{})
		return
	}
	keys, err := h.cephKeys.List(r.Context(), proj.ID, svcID)
	if err != nil {
		h.fail(w, err)
		return
	}
	out := make([]s3KeyDTO, 0, len(keys))
	secrets := r.URL.Query().Get("secrets") != "false"
	if secrets && len(keys) > 0 {
		h.projectAudit(u, proj, "CLOUD_RESOURCE_ACTION")
	}
	for i := range keys {
		if !secrets {
			keys[i].SecretKey = ""
		}
		out = append(out, s3KeyDTO{
			ID: keys[i].ID, Name: keys[i].Name, RGWUID: keys[i].RGWUID,
			AccessKey: keys[i].AccessKey, SecretKey: keys[i].SecretKey, CreatedAt: keys[i].CreatedAt,
		})
	}
	httpx.List(w, r, out)
}

// s3KeyAudit writes a project event that names the key by its id and name, never by its access or secret key.
func (h *Handler) s3KeyAudit(u *user.User, p *Project, action string, key *cephcred.S3Key) {
	ev := projectEvent(u)
	ev.EventContext = audit.ContextProject
	ev.Action = action
	ev.ResourceType = audit.ResourceProject
	ev.ResourceID = p.ID
	ev.ResourceDisplayName = p.Name
	ev.OrganizationID = p.OrganizationID
	ev.ProjectID = p.ID
	ev.ResourceMetadata = map[string]any{"field": "s3Key", "keyId": key.ID, "name": key.Name}
	ev.Outcome = audit.OutcomeSuccess
	h.audit.LogAsync(ev)
}

// s3KeyCreate handles POST /project/{id}/s3-keys {name} → provisions an extra RGW user and returns its
// access/secret keys. A name that exists is a 409: only the rotate route replaces a secret. The uid is always
// "<projectUid>-<name>", enforced by client.assertOwnedUID.
func (h *Handler) s3KeyCreate(w http.ResponseWriter, r *http.Request) {
	u, ok := h.principal(w, r)
	if !ok {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	proj, ok := h.project(w, r, u, rbac.ProjectCloudResourceAPIAcc) // credentials → api_access, not manage (F2)
	if !ok {
		return
	}
	if err := refuseNewUsage(proj); err != nil {
		h.fail(w, err)
		return
	}
	var req struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		h.fail(w, httpx.BadRequest("invalid request body"))
		return
	}
	if err := cephcred.ValidateKeyName(req.Name); err != nil {
		h.fail(w, httpx.BadRequest(err.Error()))
		return
	}
	cc, svcID, ok := h.cephServiceOfProject(w, r, proj, true)
	if !ok {
		return
	}
	if h.cephKeys == nil {
		httpx.Err(w, http.StatusServiceUnavailable, http.StatusServiceUnavailable, "s3 keys not configured")
		return
	}
	uid := cc.ChildUID(req.Name)
	key := &cephcred.S3Key{ProjectID: proj.ID, ServiceID: svcID, Name: req.Name, RGWUID: uid}
	var storeErr error
	ctx, cancel := keyChange(r)
	defer cancel()
	err := h.cephKeys.Create(ctx, key, func(ctx context.Context) (access, secret string, err error) {
		access, secret, storeErr = cc.CreateChildKey(ctx, uid, "proxcloud-"+proj.ID+"-"+req.Name)
		return access, secret, storeErr
	})
	switch {
	case errors.Is(err, cephcred.ErrKeyExists):
		h.fail(w, httpx.NewError(http.StatusConflict, http.StatusConflict,
			fmt.Sprintf("This project already has an S3 key named %q. Rotate that key for a new secret, or choose another name", req.Name)))
		return
	case errors.Is(err, cephcred.ErrKeyBusy):
		h.failS3Key(w, err)
		return
	case storeErr != nil:
		h.failBucketFeature(w, storeErr)
		return
	case err != nil:
		h.fail(w, err)
		return
	}
	h.s3KeyAudit(u, proj, "CLOUD_RESOURCE_CREATE", key)
	httpx.OK(w, s3KeyDTO{ID: key.ID, Name: key.Name, RGWUID: key.RGWUID,
		AccessKey: key.AccessKey, SecretKey: key.SecretKey, CreatedAt: key.CreatedAt})
}

// keyChange is the context for a change of an S3 key. A caller that hangs up must not cut it between the object store and
// the row, which would leave a key at the store that the portal does not know.
func keyChange(r *http.Request) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(r.Context()), time.Minute)
}

// s3StoreError marks an error of the object store among those of a key change.
type s3StoreError struct{ error }

// failS3Key answers a change of an S3 key that did not happen.
func (h *Handler) failS3Key(w http.ResponseWriter, err error) {
	var store s3StoreError
	switch {
	case errors.Is(err, cephcred.ErrKeyBusy):
		h.fail(w, httpx.NewError(http.StatusConflict, http.StatusConflict,
			"This S3 key is being changed by another request. Reload the keys, then try again if it is still needed"))
	case errors.As(err, &store):
		h.failBucketFeature(w, store.error)
	default:
		h.fail(w, err)
	}
}

// s3CredentialsRotate handles POST /project/{id}/s3-credentials/rotate: issue a new access/secret pair for
// the PROJECT's own RGW user and retire the old one. Any tool still using the old key breaks immediately —
// that is what rotation means.
func (h *Handler) s3CredentialsRotate(w http.ResponseWriter, r *http.Request) {
	u, ok := h.principal(w, r)
	if !ok {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	proj, ok := h.project(w, r, u, rbac.ProjectCloudResourceAPIAcc) // credentials → api_access, not manage (F2)
	if !ok {
		return
	}
	if err := refuseNewUsage(proj); err != nil {
		h.fail(w, err)
		return
	}
	cc, svcID, ok := h.cephServiceOfProject(w, r, proj, false)
	if !ok {
		return
	}
	if h.cephCreds == nil {
		httpx.Err(w, http.StatusServiceUnavailable, http.StatusServiceUnavailable, "ceph credentials not configured")
		return
	}
	var cred *cephcred.Credential
	var access, secret string
	var rotErr error
	ctx, cancel := keyChange(r)
	defer cancel()
	err := h.cephCreds.Exclusive(ctx, proj.ID, svcID, func(ctx context.Context) (err error) {
		if cred, err = h.cephCreds.Get(ctx, proj.ID, svcID); err != nil {
			return err
		}
		if cred == nil {
			return httpx.NotFound("Project is not provisioned on the object storage service")
		}
		if access, secret, rotErr = cc.RotateKey(ctx, cred.RGWUID, func(access, secret string) error {
			cred.AccessKey, cred.SecretKey = access, secret
			return h.cephCreds.Save(ctx, cred)
		}); access == "" {
			return s3StoreError{rotErr}
		}
		return nil
	})
	if err != nil {
		h.failS3Key(w, err)
		return
	}
	h.projectAudit(u, proj, "CLOUD_RESOURCE_ACTION")
	s3Endpoint, websiteEndpoint, region := cc.Endpoints()
	out := map[string]any{
		"accessKey": access, "secretKey": secret, "rgwUid": cred.RGWUID,
		"s3Endpoint": s3Endpoint, "websiteEndpoint": websiteEndpoint, "region": region,
	}
	if rotErr != nil {
		out["warning"] = oldKeyKept(proj, rotErr)
	}
	httpx.OK(w, out)
}

// oldKeyKept is the warning of a rotation whose new key works while the old one is still live. The store's own answer
// names its admin address, so it goes to the log only.
func oldKeyKept(proj *Project, err error) string {
	slog.Warn("s3 key rotation: remove the old key", "project", proj.ID, "err", err)
	return "The new key works, but the old key could not be removed and still works. Rotate again or contact your operator."
}

// s3KeyRotate handles POST /project/{id}/s3-keys/{keyId}/rotate for an EXTRA key. Grants are attached to
// the RGW user (not the key), so bucket access survives a rotation untouched.
func (h *Handler) s3KeyRotate(w http.ResponseWriter, r *http.Request) {
	u, ok := h.principal(w, r)
	if !ok {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	proj, ok := h.project(w, r, u, rbac.ProjectCloudResourceAPIAcc) // credentials → api_access, not manage (F2)
	if !ok {
		return
	}
	if err := refuseNewUsage(proj); err != nil {
		h.fail(w, err)
		return
	}
	cc, svcID, ok := h.cephServiceOfProject(w, r, proj, false)
	if !ok {
		return
	}
	if h.cephKeys == nil {
		httpx.Err(w, http.StatusServiceUnavailable, http.StatusServiceUnavailable, "s3 keys not configured")
		return
	}
	var key *cephcred.S3Key
	var rotErr error
	keyID := chi.URLParam(r, "keyId")
	ctx, cancel := keyChange(r)
	defer cancel()
	err := h.cephKeys.Exclusive(ctx, keyID, func(ctx context.Context) (err error) {
		if key, err = h.cephKeys.GetOwned(ctx, keyID, proj.ID, svcID); err != nil {
			return err
		}
		if key == nil {
			return httpx.NotFound("S3 key not found")
		}
		var access string
		if access, _, rotErr = cc.RotateKey(ctx, key.RGWUID, func(access, secret string) error {
			key.AccessKey, key.SecretKey = access, secret
			return h.cephKeys.Save(ctx, key)
		}); access == "" {
			return s3StoreError{rotErr}
		}
		return nil
	})
	if err != nil {
		h.failS3Key(w, err)
		return
	}
	h.s3KeyAudit(u, proj, "CLOUD_RESOURCE_ACTION", key)
	// One stable response shape: the key DTO, with `warning` set only when the old key could not be retired.
	dto := s3KeyDTO{ID: key.ID, Name: key.Name, RGWUID: key.RGWUID,
		AccessKey: key.AccessKey, SecretKey: key.SecretKey, CreatedAt: key.CreatedAt}
	if rotErr != nil {
		dto.Warning = oldKeyKept(proj, rotErr)
	}
	httpx.OK(w, dto)
}

// s3KeyDelete handles DELETE /project/{id}/s3-keys/{keyId}: revoke the key's grants from every bucket of
// the project FIRST (so no policy is left naming a principal that no longer exists), then purge the RGW
// user and drop the stored document.
func (h *Handler) s3KeyDelete(w http.ResponseWriter, r *http.Request) {
	u, ok := h.principal(w, r)
	if !ok {
		return
	}
	proj, ok := h.project(w, r, u, rbac.ProjectCloudResourceAPIAcc) // credentials → api_access, not manage (F2)
	if !ok {
		return
	}
	cc, svcID, ok := h.cephServiceOfProject(w, r, proj, false)
	if !ok {
		return
	}
	if h.cephKeys == nil {
		httpx.Err(w, http.StatusServiceUnavailable, http.StatusServiceUnavailable, "s3 keys not configured")
		return
	}
	keyID := chi.URLParam(r, "keyId")
	// Not beside a rotation: its save would write the row of the deleted key back.
	var key *cephcred.S3Key
	err := h.cephKeys.Exclusive(r.Context(), keyID, func(ctx context.Context) (err error) {
		if key, err = h.cephKeys.GetOwned(ctx, keyID, proj.ID, svcID); err != nil {
			return err
		}
		if key == nil {
			return httpx.NotFound("S3 key not found")
		}
		// Best-effort grant cleanup across the project's cached buckets on this service.
		if buckets, err := h.cloud.FindByProjectAndType(ctx, proj.ID, cloud.TypeBucket); err == nil {
			for i := range buckets {
				if buckets[i].ServiceID != svcID {
					continue
				}
				_ = cc.RevokeBucketAccess(ctx, buckets[i].ExternalID, key.RGWUID)
			}
		}
		if err := cc.DeleteChildKey(ctx, key.RGWUID); err != nil {
			return s3StoreError{err}
		}
		return h.cephKeys.Delete(ctx, key.ID)
	})
	if err != nil {
		h.failS3Key(w, err)
		return
	}
	h.s3KeyAudit(u, proj, "CLOUD_RESOURCE_DELETE", key)
	httpx.Accepted(w)
}
