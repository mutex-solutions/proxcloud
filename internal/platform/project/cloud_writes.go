package project

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"mime"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/google/uuid"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/client"
	"github.com/mutex-solutions/proxcloud/internal/cloud/providers"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/paging"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// cloud_writes.go = the client write surface (client cloud-resource create/delete/action),
// project-membership + project:cloud_resource:manage gated. Proxmox, kamaji and dbaas fork to
// their own services; ceph-s3 bucket writes + cache go through providers.WriteService over the
// project's ceph client.

// resolveServiceID picks the externalService a project cloud call runs against. An explicit choice
// — the FE's `x-service-id` header, else `?serviceId=` — must name a service the project is attached
// to: anything else is a 400 (errNotAttached), decided before any provider is touched. Falling back
// to the default would run the call on another provider (#215: a BUCKET create for an S3 store the
// project was never attached to went to Proxmox). Only when the request names no service does it
// default: a Proxmox service, else the project's first attached one. A `serviceId` parameter that
// is there and empty is a 400 too. ("", nil) = the project has no cloud service (the callers'
// no-service guard).
func (h *Handler) resolveServiceID(r *http.Request, p *Project) (string, error) {
	if named, err := namedService(r, p); err != nil || named != "" {
		return named, err
	}
	ids := p.ServiceIDs()
	if len(ids) == 0 {
		return "", nil
	}
	// No explicit service → prefer a Proxmox one. A ceph-s3 provider serves ONLY object-store
	// (a kamaji provider ONLY kubernetes clusters, a dbaas provider ONLY databases), so the
	// generic cloud reads that fall through here (images, flavors, servers, networks) belong to
	// the compute provider. Object-store/k8s/database callers either send x-service-id (from the
	// Location picker) or resolve the service from the resource itself.
	for _, id := range ids {
		if es, err := h.esSvc.Get(r.Context(), id); err == nil && es != nil && es.IsProxmox() {
			return id, nil
		}
	}
	return ids[0], nil // ceph/kamaji/dbaas-only project
}

// namedService is the explicit choice of resolveServiceID, "" when the request makes none.
func namedService(r *http.Request, p *Project) (string, error) {
	// `?serviceId=` with no value is a choice that went missing on the caller's side, not a request for the default:
	// defaulting would run the call on Proxmox and answer for a provider the caller never meant.
	if q := r.URL.Query(); q.Has("serviceId") && q.Get("serviceId") == "" {
		return "", httpx.BadRequest("serviceId must not be empty")
	}
	explicit := ""
	for _, id := range []string{r.Header.Get("x-service-id"), r.URL.Query().Get("serviceId")} {
		if id == "" {
			continue
		}
		if !p.HasService(id) {
			return "", errNotAttached(id)
		}
		if explicit == "" { // the header wins over the query when both name attached services
			explicit = id
		}
	}
	return explicit, nil
}

// echoableServiceID is what errNotAttached repeats back: a service id's own alphabet (externalservice's
// serviceIDRe), so a header carrying anything else is not reflected into the answer.
var echoableServiceID = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// errNotAttached refuses a request that names a service the project is not attached to (a provider
// registered after the project was created stays unattached until an operator attaches it).
func errNotAttached(id string) error {
	if !echoableServiceID.MatchString(id) {
		return httpx.BadRequest("Project is not attached to the requested service")
	}
	return httpx.BadRequest("Project is not attached to service " + id)
}

// tenantWriteService builds the bucket WriteService for a ceph-s3 provider — the
// only kind that still writes through this seam (proxmox/kamaji/dbaas fork before
// reaching it).
func (h *Handler) tenantWriteService(ctx context.Context, w http.ResponseWriter, p *Project, svcID string) (*providers.WriteService, string, bool) {
	es, err := h.esSvc.Get(ctx, svcID)
	if err != nil || es == nil {
		httpx.Err(w, http.StatusServiceUnavailable, http.StatusServiceUnavailable, "cloud service not available")
		return nil, "", false
	}
	region := p.ServiceRegion(svcID)
	if region == "" {
		region = h.defaultRegion
	}
	if !es.IsObjectStore() {
		h.fail(w, httpx.BadRequest("Resource writes are not supported on this provider"))
		return nil, "", false
	}
	cc, err := h.cephClientForProject(ctx, es, p, region)
	if err != nil {
		httpx.Err(w, http.StatusServiceUnavailable, http.StatusServiceUnavailable, "cloud client not ready")
		return nil, "", false
	}
	ws := providers.NewWriteService(cc, h.cloud)
	ws.LockProvider = func(ctx context.Context) error {
		current, err := h.esSvc.LockBillingProvider(ctx, es)
		if err != nil {
			return err
		}
		if !current {
			return httpx.NewError(http.StatusConflict, http.StatusConflict, "Object storage changed during bucket creation. Check the bucket list before trying again")
		}
		return nil
	}
	return ws, region, true
}

// failWebsite maps the static-website surface's errors: asking a non-S3 bucket for a website is a
// client mistake (400 with the reason), not a server fault. Everything else goes through the normal error path.
func (h *Handler) failWebsite(w http.ResponseWriter, err error) {
	if errors.Is(err, client.ErrWebsiteUnsupported) {
		h.fail(w, httpx.BadRequest("This object storage does not offer static website hosting"))
		return
	}
	h.failBucketFeature(w, err)
}

// cephClientForProject builds a ceph-s3 CloudClient scoped to the project's RGW tenant-user, using the
// project's stored S3 keys (cephcred) for data I/O + the provider's admin keys for stats. Errors when the
// project has no stored credential (not provisioned onto this ceph service) or the store is unwired.
func (h *Handler) cephClientForProject(ctx context.Context, es *externalservice.ExternalService, p *Project, region string) (*client.Client, error) {
	if h.cephCreds == nil || h.cloud == nil {
		return nil, fmt.Errorf("ceph credential store not configured")
	}
	cred, err := h.cephCreds.Get(ctx, p.ID, es.ID)
	if err != nil {
		return nil, err
	}
	if cred == nil {
		return nil, fmt.Errorf("project is not provisioned on the ceph object-store service")
	}
	return es.ObjectClient(ctx, region, cred.AccessKey, cred.SecretKey, cred.RGWUID, h.cloud.DB())
}

// cloudResourceList handles POST /api/v1/project/{id}/resource?type=
// → the project's cached cloud resources, filtered by type. Project-membership-gated (read).
func (h *Handler) cloudResourceList(w http.ResponseWriter, r *http.Request) {
	u, ok := h.principal(w, r)
	if !ok {
		return
	}
	proj, ok := h.project(w, r, u, rbac.ProjectCloudResourceRead)
	if !ok {
		return
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		h.fail(w, httpx.BadRequest("Invalid resource query"))
		return
	}
	if query.Has("uid") {
		h.listVolumeUID(w, r, proj)
		return
	}
	typ := query.Get("type")
	// Types that need a read-through refresh or a non-project scope before the cache answers.
	switch typ {
	case cloud.TypeKubernetesCluster:
		// Read-through refresh: the services-sync cron runs every 15 minutes, far too stale for
		// a provisioning cluster (ArgoCD already Healthy while the UI still shows Degraded /
		// 0 ready nodes). Best-effort — the cache below is the answer either way.
		h.refreshKamajiClusters(r.Context(), proj, h.esSvc.Get)
	case cloud.TypeDatabaseCluster:
		// Same read-through for provisioning databases (endpoint appears minutes after create).
		h.refreshDbaasClusters(r.Context(), proj, h.esSvc.Get)
	case cloud.TypeSandbox:
		// Sandboxes start in seconds and end at their timeout: the cache must follow live.
		h.refreshSandboxes(r.Context(), proj, h.esSvc.Get)
	case cloud.TypeKeypair:
		if !allowsUnscopedAccess(r.Context()) {
			h.fail(w, httpx.Forbidden("SSH keys belong to the account."))
			return
		}
		// KEYPAIR is a USER-scoped identity resource (blank projectId — see providers/write.go),
		// so a project list never returns it. List by user (same uid the create path
		// stamps on cr.UserID), like resourceStats counts it.
		uid := u.ID
		if uid == "" {
			uid = u.Sub
		}
		pg, ok := paging.FromRequest(w, r)
		if !ok {
			return
		}
		if pg.Active {
			kps, next, prev, err := h.cloud.PageByUserAndType(r.Context(), uid, cloud.TypeKeypair, pg)
			if err != nil {
				h.fail(w, err)
				return
			}
			httpx.CursorList(w, kps, pg.Limit, next, prev)
			return
		}
		kps, err := h.cloud.FindAllByUserID(r.Context(), uid)
		if err != nil {
			h.fail(w, err)
			return
		}
		out := make([]cloud.CloudResource, 0, len(kps))
		for _, cr := range kps {
			if keypairOwnedByUser(&cr, uid) {
				out = append(out, cr)
			}
		}
		httpx.List(w, r, out)
		return
	}
	pg, ok := paging.FromRequest(w, r)
	if !ok {
		return
	}
	_, elsewhere, err := h.listLocation(r, proj)
	if err != nil {
		h.fail(w, err)
		return
	}
	out, next, prev, err := h.cloud.ListByProjectAndType(r.Context(), proj.ID, typ, elsewhere, pg)
	if err != nil {
		h.fail(w, err)
		return
	}
	h.stampServerEgress(r.Context(), proj.ID, stampRows(out))
	h.stampServerRebuilds(r.Context(), proj.ID, stampRows(out))
	showDatabaseDisks(out)
	for i := range out {
		if out[i].Type == cloud.TypeVolume && out[i].MovingSince != nil {
			omitVolumeUID(&out[i])
		}
	}
	if pg.Active {
		httpx.CursorList(w, out, pg.Limit, next, prev)
		return
	}
	httpx.List(w, r, out)
}

// resourceOwnedBy is the project-scoped ownership gate (§5/§7): a cloudResource is usable by a
// request only when it exists AND belongs to the acting project. A nil row (a raw/uncached id) or a
// row owned by another project is rejected, so a read/mutate/delete never runs against an id with
// no project binding.
func resourceOwnedBy(cr *cloud.CloudResource, projectID string) bool {
	return cr != nil && cr.ProjectID == projectID
}

// ownedResourceRow loads a cloudResource cache doc by id and confirms it belongs to the project. nil for
// a miss, a non-cache raw id, or another project's resource — the caller 404s instead of acting on
// a raw externalId. An error is the 503 of a row that could not be read: it is not a missing resource.
func (h *Handler) ownedResourceRow(ctx context.Context, resourceID, projectID string) (*cloud.CloudResource, error) {
	cr, err := h.cloud.FindByID(ctx, resourceID)
	if err != nil || !resourceOwnedBy(cr, projectID) {
		return nil, httpx.AccessUnchecked(err)
	}
	return cr, nil
}

// Only a resource operation can confirm a migration. Giving access must not complete a handover.
func (h *Handler) ownedResource(ctx context.Context, resourceID string, proj *Project) (*cloud.CloudResource, error) {
	cr, err := h.ownedResourceRow(ctx, resourceID, proj.ID)
	if err != nil || cr == nil {
		return nil, err
	}
	if cr.PendingMigration != "" {
		if err := h.confirmMigration(ctx, cr); err != nil {
			return nil, err
		}
		cr.PendingMigration = ""
	}
	return cr, nil
}

// A mixed route can also reach account resources or issue a new pass. Neither is a project resource permission.
func allowsUnscopedAccess(ctx context.Context) bool {
	return rbac.Decide(rbac.Facts{Token: httpx.Token(ctx)}, "").WithinToken
}

// ownedKeypair resolves a USER-scoped KEYPAIR (blank projectId — see providers/write.go, where
// create stamps userId instead) and authorizes it by the caller's user id, so a user can only act
// on their OWN keypair. This is the identity-resource analogue of resourceOwnedBy: keypairs never
// carry a projectId, so the project-scoped gate can never match them.
func (h *Handler) ownedKeypair(ctx context.Context, resourceID string, u *user.User) (*cloud.CloudResource, error) {
	cr, err := h.cloud.FindByID(ctx, resourceID)
	uid := u.ID
	if uid == "" {
		uid = u.Sub
	}
	if err != nil || !keypairOwnedByUser(cr, uid) {
		return nil, httpx.AccessUnchecked(err)
	}
	return cr, nil
}

// keypairOwnedByUser is the user-scoped ownership gate for KEYPAIR: a keypair carries no projectId
// and belongs to the user that minted it, so authorize strictly by a non-empty userId match (a
// blank uid must never match, else it would authorize across users).
func keypairOwnedByUser(cr *cloud.CloudResource, uid string) bool {
	return cr != nil && cr.Type == cloud.TypeKeypair && cr.ProjectID == "" &&
		uid != "" && cr.UserID == uid
}

func (h *Handler) cloudGet(w http.ResponseWriter, r *http.Request) {
	u, ok := h.principal(w, r)
	if !ok {
		return
	}
	proj, ok := h.project(w, r, u, rbac.ProjectCloudResourceRead)
	if !ok {
		return
	}
	resourceID := chi.URLParam(r, "resourceId")
	if q := r.URL.Query(); q.Has("lifecycle") {
		if len(q["lifecycle"]) != 1 || (q.Get("lifecycle") != "true" && q.Get("lifecycle") != "false") {
			h.fail(w, httpx.BadRequest("lifecycle must be a single true or false value"))
			return
		}
		if q.Get("lifecycle") == "true" {
			h.cloudGetLifecycle(w, r, proj.ID, resourceID)
			return
		}
	}
	cr, err := h.cloud.FindByID(r.Context(), resourceID)
	if err != nil {
		h.fail(w, err)
		return
	}
	if cr != nil && cr.ProjectID != proj.ID {
		cr = nil
	}
	if cr == nil {
		h.fail(w, httpx.NotFound("Resource not found"))
		return
	}
	var networkIDs, securityGroupIDs any = "unavailable", "unavailable"
	volumeVerified := false
	// Best-effort live refresh — never fail the read if the cloud is unreachable.
	es, eerr := h.esSvc.Get(r.Context(), cr.ServiceID)
	if cr.Type == cloud.TypeSecurityGroup {
		if eerr != nil {
			es = nil
		}
		cr = h.groupDetail(r.Context(), proj, es, cr)
	} else if cr.Type == cloud.TypeBucket {
		if eerr != nil {
			es = nil
		}
		cr = h.bucketDetail(r.Context(), proj, es, cr)
	} else if eerr == nil && es != nil {
		switch {
		case es.IsProxmox() && cr.Type == cloud.TypeVolume && (cr.UID != "" || es.Config["volumeIdentity"] == true):
			if ps, err := h.pveFor(es); err == nil {
				volumeVerified = h.verifyVolumeUID(r.Context(), ps, es, proj, cr) == nil
			}
		case es.IsProxmox() && cr.Type == cloud.TypeServer:
			if ps, perr := h.pveFor(es); perr == nil {
				vm, _ := h.pveRefreshServerRow(r.Context(), ps, proj, cr)
				networkIDs, securityGroupIDs = ps.ReadServerAttachments(r.Context(), cr, vm)
				h.stampReservedMediaEject(r.Context(), cr, vm)
			}
		default:
			cr = h.readListedResource(r.Context(), proj, es, cr, h.cloud.FindByID)
			if cr == nil {
				h.fail(w, httpx.NotFound("Resource not found"))
				return
			}
		}
	}
	// Attach the monthly price (the FE server-detail Pricing tab reads model.vps.pricePlan). Set
	// AFTER the refresh/persist so the computed preview isn't written to the cache.
	if cr.Type == cloud.TypeVolume && !volumeVerified {
		omitVolumeUID(cr)
	}
	h.attachPricePlan(r.Context(), proj, cr)
	h.stampServerEgress(r.Context(), proj.ID, []*cloud.CloudResource{cr})
	h.stampServerRebuilds(r.Context(), proj.ID, []*cloud.CloudResource{cr})
	cr.ShowDatabaseDisk(time.Now())
	// Attachments belong only to this reply, after the ordinary refresh has finished writing.
	if cr.Type == cloud.TypeServer {
		if cr.Data == nil {
			cr.Data = map[string]any{}
		}
		server, _ := cr.Data["server"].(map[string]any)
		if server == nil {
			server = map[string]any{}
			cr.Data["server"] = server
		}
		server["networkIds"], server["securityGroupIds"] = networkIDs, securityGroupIDs
	}
	httpx.OK(w, *cr)
}

func (h *Handler) cloudGetLifecycle(w http.ResponseWriter, r *http.Request, projectID, resourceID string) {
	q := r.URL.Query()
	kind := q.Get("type")
	if len(q["type"]) != 1 || (kind != cloud.TypeDatabaseCluster && kind != cloud.TypeKubernetesCluster) {
		h.fail(w, httpx.BadRequest("lifecycle requires type=DATABASE_CLUSTER or type=KUBERNETES_CLUSTER"))
		return
	}
	headers, service := r.Header.Values("X-Service-Id"), q.Get("serviceId")
	if len(headers) > 1 || len(q["serviceId"]) > 1 || q.Has("serviceId") && service == "" ||
		len(headers) == 1 && (headers[0] == "" || q.Has("serviceId") && service != headers[0]) {
		h.fail(w, httpx.BadRequest("lifecycle requires an unambiguous service"))
		return
	}
	service = cmp.Or(r.Header.Get("X-Service-Id"), service)
	if service == "" {
		h.fail(w, httpx.BadRequest("lifecycle requires an explicit service"))
		return
	}
	view, err := h.cloud.ReadManagedLifecycle(r.Context(), projectID, resourceID, service, kind)
	if err != nil {
		h.fail(w, err)
		return
	}
	if view == nil {
		h.fail(w, httpx.NotFound("Resource not found"))
		return
	}
	httpx.OK(w, view)
}

// For resources refreshed by a list, return the row after reconciliation, not the
// snapshot that selected the provider. An archived row is gone; a failed read is not.
func (h *Handler) readListedResource(ctx context.Context, p *Project, es *externalservice.ExternalService, cr *cloud.CloudResource, find func(context.Context, string) (*cloud.CloudResource, error)) *cloud.CloudResource {
	switch {
	case es.IsKamaji() && cr.Type == cloud.TypeKubernetesCluster:
		h.refreshKamajiService(ctx, p.ID, es)
	case es.IsDbaas() && cr.Type == cloud.TypeDatabaseCluster:
		h.refreshDbaasService(ctx, p, es)
	case es.IsSandbox() && cr.Type == cloud.TypeSandbox:
		h.refreshSandboxService(ctx, p, es)
	default:
		return cr
	}
	fresh, err := find(ctx, cr.ID)
	if err != nil {
		return cr
	}
	if !resourceOwnedBy(fresh, p.ID) {
		return nil
	}
	return fresh
}

func showDatabaseDisks(rows []cloud.CloudResource) {
	for i := range rows {
		rows[i].ShowDatabaseDisk(time.Now())
	}
}

// tryTenantClient builds a tenant-scoped cloud client, returning ok=false (no error written) on any
// failure — for best-effort live reads where the cached resource is the fallback.
func (h *Handler) tryTenantClient(ctx context.Context, p *Project, svcID string) (*client.Client, bool) {
	es, err := h.esSvc.Get(ctx, svcID)
	if err != nil || es == nil {
		return nil, false
	}
	region := p.ServiceRegion(svcID)
	if region == "" {
		region = h.defaultRegion
	}
	// ceph-s3 is the only kind with a client here (proxmox goes through pve.Service).
	if !es.IsObjectStore() {
		return nil, false
	}
	cc, err := h.cephClientForProject(ctx, es, p, region)
	if err != nil {
		return nil, false
	}
	return cc, true
}

// ErrProjectDeleting refuses creates and actions on a project on its way out: teardown lists what exists once, so anything
// made after that would stay behind with nothing to remove it. Deletes stay open.
var ErrProjectDeleting = httpx.NewError(http.StatusConflict, http.StatusConflict, "This project is being deleted")

// errProjectDisabled refuses what would add usage to a DISABLED project: metering, the sync and rating cover only ENABLED ones,
// so anything started here would run free. An operator's disable only the operator lifts. The other sentence has to be true
// for every other cause (a profile that is suspended, not active yet or missing, or nothing any more), so it claims no debt.
func errProjectDisabled(p *Project) error {
	const keep = " You can still read, stop and delete its resources."
	if p.DisabledByOperator {
		return httpx.NewError(http.StatusConflict, http.StatusConflict,
			"This project was suspended by your platform operator: nothing can be created or started until they enable it again. Contact your operator."+keep)
	}
	return httpx.NewError(http.StatusConflict, http.StatusConflict,
		"This project is suspended or not active: nothing can be created or started until it is active. Open or reload the project in the console and check Billing for missing billing details, a missing payment method, unpaid bills or a low balance, or contact your platform operator."+keep)
}

// refuseNewUsage is the gate of whatever adds to a project: a create, an upload, a new key.
func refuseNewUsage(p *Project) error {
	switch {
	case p.Deleting():
		return ErrProjectDeleting
	case p.IsDisabled():
		return errProjectDisabled(p)
	}
	return nil
}

// cloudActionName is the action a request asks for: INVOKEACTION carries its name in data.action, in any case.
func cloudActionName(action string, data map[string]any) string {
	if action == "INVOKEACTION" {
		return strings.ToUpper(strAny(data["action"]))
	}
	return action
}

func cloudReadAction(action string) bool {
	return strings.HasPrefix(action, "GET_") || strings.HasPrefix(action, "LIST_") || strings.HasPrefix(action, "SHOW_") || strings.HasPrefix(action, "IS_")
}

// allowedWhileDisabled is every action a DISABLED project keeps: reads, and what lowers its usage or clears the way for a
// delete. An allow-list, so an action added later is refused until someone decides otherwise. Reads go by name: every action
// reading state is called GET_, LIST_, SHOW_ or IS_, and DOWNLOAD reads an object.
func allowedWhileDisabled(action string, data map[string]any) bool {
	action = cloudActionName(action, data)
	if cloudReadAction(action) {
		return true
	}
	switch action {
	case "DOWNLOAD",
		"STOP", "SHUTOFF", "SHUTDOWN",
		"DETACH", "DETACH_PUBLIC_NETWORK", "DISABLE_PROTECTION",
		"DELETE_SNAPSHOT", "DELETE_BACKUP", "DELETE_OBJECT",
		"DISABLE_WEBSITE", "MAKE_BUCKET_PRIVATE", "REVOKE_KEY":
		return true
	}
	return false
}

// cloudTypeName is the form of every cloud resource type (cloud.Type*): capitals and underscores, at most 40 bytes.
var cloudTypeName = regexp.MustCompile(`^[A-Z][A-Z_]{0,39}$`)

// createRecorder is the writer of one cloud create: it keeps the status answered and the error behind the answer
// (httpx.WriteError tells it), for cloudCreateFailed.
type createRecorder struct {
	middleware.WrapResponseWriter
	err error
}

func (c *createRecorder) Failed(err error) { c.err = err }

// bucketCreateConflict is the 409 (400 for a reserved name) answer for the object-store errors a bucket create can hand back to the caller.
// ErrStoreUserMissing means the store was installed again and does not know the project's S3 user until its
// credentials are rotated.
func bucketCreateConflict(err error) *httpx.HTTPError {
	switch {
	case errors.Is(err, client.ErrBucketNameTaken):
		return httpx.NewError(http.StatusConflict, http.StatusConflict,
			"Bucket name is already taken — S3 bucket names are globally unique")
	case errors.Is(err, client.ErrBucketNameReserved):
		return httpx.BadRequest("This bucket name is reserved by the object store. Choose another name")
	case errors.Is(err, client.ErrStoreUserMissing):
		return httpx.NewError(http.StatusConflict, http.StatusConflict,
			"The object store does not know this project's S3 user, for example because it was installed again. Rotate the S3 credentials of this project, then try again")
	case errors.Is(err, client.ErrProjectQuotaExceeded):
		return httpx.NewError(http.StatusConflict, http.StatusConflict, err.Error())
	}
	return nil
}

// cloudCreateFailed writes the audit event of a create that was refused or failed, whatever the resource type: without
// it only a create that worked leaves a trace, and an operator cannot see that a tenant was turned away, nor why. body
// is the request, read for the type and the name alone (the rest may hold secrets). errorMessage is what the tenant
// was answered; internalReason is the backend's own error, which only an operator's query returns (audit.Filter).
func (h *Handler) cloudCreateFailed(u *user.User, p *Project, rec *createRecorder, body []byte) {
	status := rec.Status()
	if status < http.StatusBadRequest {
		return
	}
	var req providers.CreateRequest
	_ = json.Unmarshal(body, &req)
	// Both come from a request that was refused, perhaps for what they are: a type that is not the name of one is
	// left out, and the name is cut, as are the answer (it may quote the request) and the reason, so that a refused
	// create cannot store what it likes in the audit log.
	if !cloudTypeName.MatchString(req.Type) {
		req.Type = ""
	}
	cut := func(s string, n int) string {
		if len(s) > n {
			s = strings.ToValidUTF8(s[:n], "")
		}
		return s
	}
	ev := newCloudResourceEvent(u, p, "CLOUD_RESOURCE_CREATE", "", &cloud.CloudResource{Type: req.Type, Data: req.Data})
	ev.ResourceDisplayName = cut(ev.ResourceDisplayName, 255)
	delete(ev.ResourceMetadata, "cacheId")
	ev.ResourceMetadata["httpStatus"] = status
	ev.Outcome, ev.ErrorMessage = audit.OutcomeFailure, http.StatusText(status)
	var he *httpx.HTTPError
	switch {
	case errors.As(rec.err, &he):
		ev.ErrorMessage = he.Msg
		if he.Cause != nil {
			ev.InternalReason = he.Cause.Error()
		}
	case rec.err != nil:
		ev.ErrorMessage, ev.InternalReason = "internal.error", rec.err.Error()
	}
	ev.ErrorMessage, ev.InternalReason = cut(ev.ErrorMessage, 1000), cut(ev.InternalReason, 2000)
	h.audit.LogAsync(ev)
}

// maxCreateBody caps the body of a create. The largest field of any create is a server's user data (64 KiB).
const maxCreateBody = 1 << 20

// Only stand-alone customer creates use this policy. Cluster controllers, actions,
// sync and billing must still work when the operator stops taking new orders.
var createOffer = map[string]string{
	cloud.TypeServer: "compute", cloud.TypeApp: "compute", cloud.TypeVolume: "volume", cloud.TypeLoadBalancer: "load-balancer",
	cloud.TypeKubernetesCluster: "kubernetes", cloud.TypeDatabaseCluster: "database", cloud.TypeSandbox: "sandbox",
	cloud.TypeShare: "shares", cloud.TypeBucket: "object-store", cloud.TypeDNSZone: "dns",
}

var offerLabels = map[string]string{
	"compute": "Servers", "volume": "Volumes", "load-balancer": "Load balancers",
	"kubernetes": "Kubernetes clusters", "database": "Databases",
	"shares": "File shares", "object-store": "Buckets", "dns": "DNS zones", "registry": "Registry tokens for new customers",
	"sandbox": "Sandboxes", "functions": "Functions",
	externalservice.OfferKubernetesGPUs: "New node groups with GPUs, and more nodes for one that is there,",
}

// errLocationOff is the answer to whatever makes or enlarges something on a provider that the operator has set to DISABLED.
var errLocationOff = httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable, "This location takes no new work now.")

// requireOffer refuses a new resource on a provider that is DISABLED, whatever its product ("" for one that has no switch
// of its own), and a product that the operator does not offer there. What runs, reads, deletes, and the work and the
// clusters' controllers that were there before do not ask it.
func requireOffer(es *externalservice.ExternalService, service string) error {
	if es != nil && es.IsDisabled() {
		return errLocationOff
	}
	if service == "" || es != nil && es.Offered(service) {
		return nil
	}
	return httpx.Forbidden(offerLabels[service] + " are not offered at this location.")
}

// ordersMore names the actions that make something new on the provider of a resource that is there. Those that ask for an
// amount are judged where the amount is known: holdPVEGrowth, kamajiHydrateGroups and dbaasOrdersMore.
func ordersMore(resourceType, action string, data map[string]any) bool {
	action = cloudActionName(action, data)
	switch resourceType {
	case cloud.TypeServer:
		return action == "CREATE_SNAPSHOT" || action == "CREATE_BACKUP" || action == "ATTACH_PUBLIC_NETWORK"
	case cloud.TypeVolume:
		return action == "RETYPE" // the disk is written anew on another storage
	case cloud.TypeNetwork:
		return action == "ADD_SUBNET"
	case cloud.TypeShare:
		return action == "EXTEND"
	case cloud.TypeKubernetesCluster:
		return action == "SET_HA"
	}
	return false
}

func (h *Handler) cloudCreate(w http.ResponseWriter, r *http.Request) {
	u, ok := h.principal(w, r)
	if !ok {
		return
	}
	proj, err := h.svc.getProject(r.Context(), u.Sub, chi.URLParam(r, "id"), rbac.ProjectCloudResourceManage)
	if err != nil {
		h.fail(w, err)
		return
	}
	// From here on a create that does not succeed leaves a FAILURE audit event (cloudCreateFailed). The body is read
	// whole, for its type and name and for the Idempotency-Key's hash: a create is JSON of a few kilobytes, and
	// one over maxCreateBody is refused here instead of being passed on in part.
	head, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxCreateBody))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			httpx.Err(w, http.StatusRequestEntityTooLarge, http.StatusRequestEntityTooLarge, "The request body is too large")
		} else {
			h.fail(w, httpx.BadRequest("invalid request body"))
		}
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(head))
	// Connecting a zone at Cloudflare (zoneConnect) uses somebody's token there: that is api_access, and manage neither gives it nor
	// is needed for it.
	connect, perm := asksToConnect(head), rbac.ProjectCloudResourceManage
	if connect {
		perm = rbac.ProjectCloudResourceAPIAcc
	}
	if err := h.policy.RequireProjectPermission(r.Context(), u.Sub, proj, perm); err != nil {
		h.fail(w, err)
		return
	}
	// Check the resource type before idempotency can replay an earlier account-scoped request.
	var req providers.CreateRequest
	decodeErr := json.NewDecoder(r.Body).Decode(&req)
	if !allowsUnscopedAccess(r.Context()) {
		if decodeErr != nil {
			h.fail(w, httpx.BadRequest("invalid request body"))
			return
		}
		if req.Type == cloud.TypeKeypair || req.Type == cloud.TypeServer && strAny(req.Data["keyName"]) != "" {
			h.fail(w, httpx.Forbidden("SSH keys belong to the account."))
			return
		}
	}
	if decodeErr == nil && req.Type == cloud.TypeApp {
		if err := h.appAccess(r.Context(), u, proj, req.Data); err != nil {
			h.fail(w, err)
			return
		}
	}
	attempt := &createAttempt{}
	r = r.WithContext(context.WithValue(r.Context(), createAttemptKey{}, attempt))
	finish, handled := h.idempotentCreate(w, r, proj, head)
	if handled {
		return
	}
	rec := &createRecorder{WrapResponseWriter: middleware.NewWrapResponseWriter(w, r.ProtoMajor)}
	var answer bytes.Buffer
	rec.Tee(&answer)
	defer func() { finish(rec.Status(), answer.Bytes()) }()
	defer func() { h.cloudCreateFailed(u, proj, rec, head) }()
	w = rec
	if err := refuseNewUsage(proj); err != nil {
		h.fail(w, err)
		return
	}
	svcID, err := h.resolveServiceID(r, proj)
	if err != nil {
		h.fail(w, err)
		return
	}
	if svcID == "" {
		h.fail(w, httpx.BadRequest("Project has no cloud service"))
		return
	}
	// A SANDBOX create that names no service goes to the project's sandbox service (the default
	// resolution prefers Proxmox, which cannot create sandboxes); with several it has to name one (sandboxPlace). Peeks
	// the type only, in the head read above.
	if r.Header.Get("x-service-id") == "" && r.URL.Query().Get("serviceId") == "" {
		var peek struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(head, &peek) == nil && peek.Type == cloud.TypeSandbox {
			id, err := h.sandboxPlace(r, proj, "sandboxes", nil)
			if err != nil {
				h.fail(w, err)
				return
			}
			svcID = cmp.Or(id, svcID)
		}
	}
	if connect && r.Header.Get("x-service-id") == "" && r.URL.Query().Get("serviceId") == "" {
		if id := h.hostedDNSOf(r.Context(), proj); id != "" { // connecting a zone names no service, as with a sandbox
			svcID = id
		}
	}
	// A volume or an image of a server is made on that server's provider, whatever service the request names: its quota
	// and its volume types count, and another Proxmox has another server under the same VM number.
	if id := h.serviceOfNamedServer(r.Context(), proj, head); id != "" {
		svcID = id
	}
	es, err := h.esSvc.Get(r.Context(), svcID)
	if connect && (err != nil || es == nil || !es.IsHostedDNS()) {
		if err := h.policy.RequireProjectPermission(r.Context(), u.Sub, proj, rbac.ProjectCloudResourceManage); err != nil {
			h.fail(w, err)
			return
		}
	}
	if err != nil || es == nil {
		httpx.Err(w, http.StatusServiceUnavailable, http.StatusServiceUnavailable, "cloud service not available")
		return
	}
	if decodeErr != nil {
		h.fail(w, httpx.BadRequest("invalid request body"))
		return
	}
	if req.Type == cloud.TypeApp && !es.IsProxmox() {
		h.fail(w, httpx.BadRequest("Choose a Proxmox location for this app"))
		return
	}
	// Connecting a hosted zone can also replace its token. Check the offer there,
	// where we can tell a new connection from an existing one.
	if es.IsHostedDNS() {
		h.zoneConnect(w, r, u, proj, es, req)
		return
	}
	if req.Type == cloud.TypeDatabaseCluster || req.Type == cloud.TypeKubernetesCluster {
		if err := accessEnvelope(head); err != nil {
			h.fail(w, httpx.BadRequest(err.Error()))
			return
		}
	}
	service := createOffer[req.Type]
	if req.Type == cloud.TypeDatabaseCluster && req.Data["restoreFrom"] != nil {
		service = "" // dbaasSpecFromData and checkRestore validate the source before any write
	}
	if req.Type != cloud.TypeKeypair { // an SSH key is the account's, and nothing of it is on the provider
		if err := requireOffer(es, service); err != nil {
			h.fail(w, err)
			return
		}
	}
	// Each create handler marks its first possible write after preflight.
	switch {
	case es.IsSandbox():
		h.sandboxCreate(w, r, u, proj, es, req)
		return
	case es.IsKamaji():
		h.kamajiCreate(w, r, u, proj, es, req)
		return
	case es.IsDbaas():
		h.dbaasCreate(w, r, u, proj, es, req)
		return
	case es.IsTrueNAS():
		h.shareCreate(w, r, u, proj, es, req)
		return
	case es.IsPowerDNS():
		h.zoneCreate(w, r, u, proj, es, req)
		return
	case es.IsProxmox():
		h.pveCreate(w, r, u, proj, es, req.Type, req.Data)
		return
	}
	ws, region, ok := h.tenantWriteService(r.Context(), w, proj, svcID)
	if !ok {
		return
	}
	if req.Data == nil {
		req.Data = map[string]any{}
	}
	if req.Type == cloud.TypeBucket {
		if herr := bucketNameErr(strAny(req.Data["bucketName"])); herr != nil {
			h.fail(w, herr)
			return
		}
	}
	uid := u.ID
	if uid == "" {
		uid = u.Sub
	}
	attempt.dispatched = true
	cr, err := ws.Create(r.Context(), svcID, region, proj.ID, uid, req)
	if err != nil {
		// The ceph-s3 bucket namespace is GLOBAL (no RGW tenants — see client.ObjectStoreConfig), so a name may
		// already be owned by this or another project. That is a client-correctable conflict, not a 500.
		if herr := bucketCreateConflict(err); herr != nil {
			h.fail(w, herr)
			return
		}
		if errors.Is(err, client.ErrObjectStoreBusy) {
			httpx.Err(w, http.StatusServiceUnavailable, http.StatusServiceUnavailable, err.Error())
			return
		}
		h.fail(w, err)
		return
	}
	h.cloudResourceAudit(u, proj, "CLOUD_RESOURCE_CREATE", "", cr)
	httpx.OK(w, *cr)
}

// cloudDeleteTimeout bounds one delete end to end once it no longer follows its request: the longest backend delete
// (a server with a replica and its disks) and the archive of the row.
const cloudDeleteTimeout = 20 * time.Minute

// detachedDelete is the request on a context that keeps its values, no longer ends with the client's connection and
// ends by itself after cloudDeleteTimeout.
func detachedDelete(r *http.Request) (*http.Request, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), cloudDeleteTimeout)
	return r.WithContext(ctx), cancel
}

// deleteType reads the optional ?type= of a cloud delete: the type the caller means to delete, "" when it names
// none. The typed MCP delete tools send it, so that a wrong id of another type is refused (409) instead of destroying
// that resource. A value that is not the name of a type is a 400, not a type that matches no row.
func deleteType(q url.Values) (string, *httpx.HTTPError) {
	if !q.Has("type") {
		return "", nil
	}
	t := q.Get("type")
	if !cloudTypeName.MatchString(t) {
		return "", httpx.BadRequest("type must be a resource type in capitals, such as SERVER")
	}
	return t, nil
}

type serverDeleteGuard struct {
	noBackups     bool
	uuid, service string
}

func parseServerDeleteGuard(r *http.Request) (serverDeleteGuard, *httpx.HTTPError) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		// Query() drops malformed pairs. Never let a dropped guard send the
		// request down the legacy path, which can purge archives. Keep legacy
		// handling of malformed unrelated parameters on unguarded requests.
		for pair := range strings.SplitSeq(r.URL.RawQuery, "&") {
			for part := range strings.SplitSeq(pair, ";") {
				key, _, _ := strings.Cut(part, "=")
				if k, e := url.QueryUnescape(key); e == nil && (k == "ifNoBackups" || k == "ifServerUUID") {
					return serverDeleteGuard{}, httpx.BadRequest("Invalid guarded deletion query")
				}
			}
		}
	}
	if q.Has("ifNoBackups") && (len(q["ifNoBackups"]) != 1 || q.Get("ifNoBackups") != "true" && q.Get("ifNoBackups") != "false") {
		return serverDeleteGuard{}, httpx.BadRequest("ifNoBackups must be a single true or false value")
	}
	guard := serverDeleteGuard{noBackups: q.Get("ifNoBackups") == "true"}
	if !q.Has("ifServerUUID") {
		return guard, nil
	}
	raw := q.Get("ifServerUUID")
	id, parseErr := uuid.Parse(raw)
	if !guard.noBackups || len(q["type"]) != 1 || q.Get("type") != cloud.TypeServer || len(q["ifServerUUID"]) != 1 ||
		parseErr != nil || id == uuid.Nil || id.String() != raw || q.Has("deleteVolumes") && (len(q["deleteVolumes"]) != 1 || q.Get("deleteVolumes") != "false") {
		return serverDeleteGuard{}, httpx.BadRequest("ifServerUUID requires one canonical nonzero UUID, type=SERVER, ifNoBackups=true and no volume cascade")
	}
	headers, service := r.Header.Values("X-Service-Id"), q.Get("serviceId")
	if len(headers) > 1 || len(q["serviceId"]) > 1 || len(headers) == 1 && (headers[0] == "" || q.Has("serviceId") && service != headers[0]) {
		return serverDeleteGuard{}, httpx.BadRequest("ifServerUUID requires an unambiguous compute service")
	}
	guard.service = cmp.Or(r.Header.Get("X-Service-Id"), service)
	if guard.service == "" {
		return serverDeleteGuard{}, httpx.BadRequest("ifServerUUID requires an explicit compute service")
	}
	guard.uuid = raw
	return guard, nil
}

func (h *Handler) cloudDelete(w http.ResponseWriter, r *http.Request) {
	u, ok := h.principal(w, r)
	if !ok {
		return
	}
	// Disconnecting a zone at Cloudflare needs the right that connecting it does (zoneConnect).
	perm := rbac.ProjectCloudResourceManage
	if cr, err := h.cloud.FindByID(r.Context(), chi.URLParam(r, "resourceId")); err != nil {
		h.fail(w, err)
		return
	} else if resourceOwnedBy(cr, chi.URLParam(r, "id")) && isHostedZone(cr) {
		perm = rbac.ProjectCloudResourceAPIAcc
	}
	proj, ok := h.project(w, r, u, perm)
	if !ok {
		return
	}
	svcID, err := h.resolveServiceID(r, proj)
	if err != nil {
		h.fail(w, err)
		return
	}
	if svcID == "" {
		h.fail(w, httpx.BadRequest("Project has no cloud service"))
		return
	}
	query := r.URL.Query()
	wantType, herr := deleteType(query)
	if herr != nil {
		h.fail(w, herr)
		return
	}
	guard, herr := parseServerDeleteGuard(r)
	if herr != nil {
		h.fail(w, herr)
		return
	}
	// The FE passes the cloudResource CACHE id. §7: require an OWNED cache row and delete by ITS
	// externalId — never fall back to the raw param, or a caller could delete another project's
	// resource (WriteService.Delete resolves by {serviceId, externalId} with no project filter).
	resourceID := chi.URLParam(r, "resourceId")
	// A project-owned cache row, OR a USER-scoped KEYPAIR (blank projectId — see providers/write.go),
	// which resourceOwnedBy can't match; authorize the latter by the caller's user id so a user only
	// ever deletes their own. Either way WriteService.Delete keys on {serviceId, externalId}.
	if guard.noBackups {
		h.cloudDeleteIfNoBackups(w, r, u, proj, resourceID, wantType, query.Get("deleteVolumes") == "true", guard)
		return
	}
	cr, err := h.ownedResource(r.Context(), resourceID, proj)
	if err == nil && cr == nil && allowsUnscopedAccess(r.Context()) {
		cr, err = h.ownedKeypair(r.Context(), resourceID, u)
	}
	if err != nil {
		h.fail(w, err)
		return
	}
	if cr != nil {
		if wantType != "" && wantType != cr.Type {
			h.fail(w, httpx.NewError(http.StatusConflict, http.StatusConflict, "This resource is a "+cr.Type+", not a "+wantType+". Nothing was deleted"))
			return
		}
		// A delete is not the client's to abandon half way: the backend destroys the resource whatever happens to
		// the connection, and a row that is not archived after it goes on being billed for a VM that is gone. So
		// the whole delete, the archive of the row included, runs on its own clock.
		var cancel context.CancelFunc
		r, cancel = detachedDelete(r)
		defer cancel()
		// Delete against the resource's OWN service (see cloudAction) — a header-resolved id could name
		// the other object-store backend, and WriteService.Delete keys on {serviceId, externalId}.
		if cr.ServiceID != "" {
			svcID = cr.ServiceID
		}
		// kamaji managed-k8s cluster: Application delete cascades the chart; archive the cache row.
		if cr.Type == cloud.TypeKubernetesCluster {
			if es, err := h.esSvc.Get(r.Context(), svcID); err == nil && es != nil && es.IsKamaji() {
				if err := h.kamajiDelete(r.Context(), es, proj, cr); err != nil {
					h.fail(w, err)
					return
				}
				h.cloudResourceAudit(u, proj, "CLOUD_RESOURCE_DELETE", "", cr)
				httpx.Accepted(w)
				return
			}
		}
		// dbaas managed database: same Application-delete cascade (the LB Service delete tears
		// down the database's load balancer).
		if cr.Type == cloud.TypeDatabaseCluster {
			if es, err := h.esSvc.Get(r.Context(), svcID); err == nil && es != nil && es.IsDbaas() {
				if err := h.dbaasDelete(r.Context(), es, proj, cr); err != nil {
					h.fail(w, err)
					return
				}
				h.cloudResourceAudit(u, proj, "CLOUD_RESOURCE_DELETE", "", cr)
				httpx.Accepted(w)
				return
			}
		}
		// sandbox: delete the CR (its pod goes with it), end the row; billing stops at the delete.
		if cr.Type == cloud.TypeSandbox {
			if es, err := h.esSvc.Get(r.Context(), svcID); err == nil && es != nil && es.IsSandbox() {
				if err := h.sandboxKill(r.Context(), u, es, proj, cr); err != nil {
					h.sandboxFail(w, err)
					return
				}
				h.cloudResourceAudit(u, proj, "CLOUD_RESOURCE_DELETE", "", cr)
				httpx.Accepted(w)
				return
			}
		}
		// A zone at Cloudflare is disconnected: the portal's records in it, then the row. The zone stays.
		if isHostedZone(cr) {
			if err := h.zoneDisconnect(r.Context(), u, proj, cr); err != nil {
				h.fail(w, err)
				return
			}
			h.cloudResourceAudit(u, proj, "CLOUD_RESOURCE_DELETE", "", cr)
			httpx.Accepted(w)
			return
		}
		// powerdns: the zone, then the row.
		if es, err := h.esSvc.Get(r.Context(), svcID); err == nil && es != nil && es.IsPowerDNS() {
			if err := h.zoneDelete(r.Context(), es, proj, cr); err != nil {
				h.fail(w, err)
				return
			}
			if err := h.cloud.DeleteAndArchive(r.Context(), cr, time.Now().UTC()); err != nil {
				h.fail(w, err)
				return
			}
			h.cloudResourceAudit(u, proj, "CLOUD_RESOURCE_DELETE", "", cr)
			httpx.Accepted(w)
			return
		}
		// truenas: the share, its SMB user and the dataset, then the row.
		if es, err := h.esSvc.Get(r.Context(), svcID); err == nil && es != nil && es.IsTrueNAS() {
			if err := h.shareDelete(r.Context(), es, proj, cr); err != nil {
				h.fail(w, err)
				return
			}
			if err := h.cloud.DeleteAndArchive(r.Context(), cr, time.Now().UTC()); err != nil {
				h.fail(w, err)
				return
			}
			h.cloudResourceAudit(u, proj, "CLOUD_RESOURCE_DELETE", "", cr)
			httpx.Accepted(w)
			return
		}
		// proxmox: destroy via the pve service, then archive the cache row here.
		if es, err := h.esSvc.Get(r.Context(), svcID); err == nil && es != nil && es.IsProxmox() {
			if cr.Type == cloud.TypeNetwork {
				// pveDeleteNetwork archives the row itself, inside the share-access lock.
				if h.pveDeleteNetwork(r.Context(), w, es, proj, cr) {
					h.cloudResourceAudit(u, proj, "CLOUD_RESOURCE_DELETE", "", cr)
					httpx.Accepted(w)
				}
				return
			}
			if herr := h.pveApplianceGuard(r.Context(), es, proj, cr); herr != nil {
				h.fail(w, herr)
				return
			}
			if herr := h.appGuard(r.Context(), es, proj, cr, ""); herr != nil {
				h.fail(w, herr)
				return
			}
			if err := h.pveDeleteResource(context.WithoutCancel(r.Context()), es, proj, cr, r.URL.Query().Get("deleteVolumes") == "true"); err != nil {
				var he *httpx.HTTPError
				if !errors.As(err, &he) {
					he = pveVolumeErr(err)
				}
				h.fail(w, he)
				return
			}
			if cr.Type != cloud.TypeApp { // pveDeleteApp archives the row itself, with the app's instance and under its lock
				if err := h.cloud.DeleteAndArchive(r.Context(), cr, time.Now().UTC()); err != nil {
					h.fail(w, err)
					return
				}
			}
			h.cloudResourceAudit(u, proj, "CLOUD_RESOURCE_DELETE", "", cr)
			httpx.Accepted(w)
			return
		}
		ws, _, ok := h.tenantWriteService(r.Context(), w, proj, svcID)
		if !ok {
			return
		}
		if err := ws.Delete(r.Context(), svcID, cr.ExternalID); err != nil {
			if errors.Is(err, client.ErrBucketNotEmpty) {
				h.fail(w, httpx.NewError(http.StatusConflict, http.StatusConflict, err.Error()))
				return
			}
			h.fail(w, err)
			return
		}
		h.cloudResourceAudit(u, proj, "CLOUD_RESOURCE_DELETE", "", cr)
		httpx.Accepted(w)
		return
	}
	// No live-listed types exist on this fork — an unknown cache id is simply gone.
	h.fail(w, httpx.NotFound("Resource not found"))
}

// cloudDeleteIfNoBackups deliberately cannot fall through to any unguarded route.
func (h *Handler) cloudDeleteIfNoBackups(w http.ResponseWriter, r *http.Request, u *user.User, proj *Project, resourceID, wantType string, deleteVolumes bool, guard serverDeleteGuard) {
	ctx := r.Context()
	// ownedResource may finalize a migration as a side effect. The guarded route only reads.
	cr, err := h.cloud.FindByID(ctx, resourceID)
	if err != nil {
		h.fail(w, httpx.AccessUnchecked(err))
		return
	}
	if !resourceOwnedBy(cr, proj.ID) {
		h.fail(w, httpx.NotFound("Resource not found"))
		return
	}
	if wantType != "" && wantType != cr.Type {
		h.fail(w, httpx.NewError(http.StatusConflict, http.StatusConflict, "This resource is a "+cr.Type+", not a "+wantType+". Nothing was deleted"))
		return
	}
	if cr.Type != cloud.TypeServer {
		h.fail(w, httpx.BadRequest("ifNoBackups applies only to a Proxmox server"))
		return
	}
	if cr.PendingMigration != "" || cr.PendingCreate() {
		h.fail(w, httpx.NewError(http.StatusConflict, http.StatusConflict, "The server's creation or handover is not confirmed. Nothing was deleted"))
		return
	}
	// This same row goes to CheckServerDeleteBackups, which independently
	// checks the VM's current SMBIOS UUID while holding provider coordination.
	if guard.uuid != "" && (cr.ServiceID != guard.service || cr.Data["pveUUID"] != guard.uuid) {
		h.fail(w, httpx.NewError(http.StatusConflict, http.StatusConflict, "The server no longer matches the planned identity. Nothing was deleted").WithDetails(map[string]string{"reason": "server_identity_changed"}))
		return
	}
	es, err := h.esSvc.Get(ctx, cr.ServiceID)
	if err != nil || es == nil {
		h.fail(w, httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable, "The server's provider could not be read. Nothing was deleted").WithCause(err))
		return
	}
	if !es.IsProxmox() {
		h.fail(w, httpx.BadRequest("ifNoBackups applies only to a Proxmox server"))
		return
	}
	if herr := h.pveApplianceGuard(ctx, es, proj, cr); herr != nil {
		h.fail(w, herr)
		return
	}
	if herr := h.appGuard(ctx, es, proj, cr, ""); herr != nil {
		h.fail(w, herr)
		return
	}
	if err := h.pveDeleteServerResource(ctx, es, proj, cr, deleteVolumes, true, func(ctx context.Context) error {
		return h.cloud.DeleteAndArchive(ctx, cr, time.Now().UTC())
	}); err != nil {
		switch {
		case errors.Is(err, pve.ErrServerHasBackups):
			h.fail(w, httpx.NewError(http.StatusConflict, http.StatusConflict, "This server has backups. Nothing was deleted").WithDetails(map[string]any{"reason": "server_has_backups"}))
		case errors.Is(err, pve.ErrBackupStoreTopologyUnknown):
			h.fail(w, httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable, "The server's backup store backing and shared availability on its current node could not be verified. Nothing was deleted").WithCause(err))
		case errors.Is(err, pve.ErrBackupInventoryUnknown):
			h.fail(w, httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable, "The server's backup inventory could not be verified. Nothing was deleted").WithCause(err))
		case errors.Is(err, pve.ErrGuardedDestroyUncertain):
			h.fail(w, httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable, "The server's deletion is unconfirmed and requires reconciliation").WithCause(err))
		case errors.Is(err, pve.ErrSeedCleanupPending):
			h.fail(w, httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable, "An unfinished provider operation requires reconciliation before server deletion can continue").WithCause(err))
		default:
			h.fail(w, pveVolumeErr(err))
		}
		return
	}
	h.cloudResourceAudit(u, proj, "CLOUD_RESOURCE_DELETE", "", cr)
	httpx.Accepted(w)
}

// cloudBulkAction handles the collection-level action (NO resourceId):
// POST /api/v1/project/{id}/cloud/action {type, action, data} with x-service-id/x-region-id →
// CustomActionResponse {result}. Serves the create-server wizard's catalog actions from the
// Proxmox provider (flavor catalog + project templates, see pveBulkAction). Unknown actions
// return an empty result (non-fatal).
func (h *Handler) cloudBulkAction(w http.ResponseWriter, r *http.Request) {
	u, ok := h.principal(w, r)
	if !ok {
		return
	}
	proj, ok := h.project(w, r, u, rbac.ProjectCloudResourceRead)
	if !ok {
		return
	}
	var req cloudActionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		h.fail(w, httpx.BadRequest("invalid request body"))
		return
	}
	svcID, err := h.resolveServiceID(r, proj)
	if err != nil {
		h.fail(w, err)
		return
	}
	if svcID != "" {
		es, err := h.esSvc.Get(r.Context(), svcID)
		if err != nil && !errors.Is(err, externalservice.ErrNotFound) {
			switch req.Action {
			case "LIST_FLAVORS", "PUBLIC_IMAGES", "PUBLIC_IMAGES_AS_CLOUD_RESOURCE":
				h.fail(w, httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable, "Cloud provider unavailable. Try again later.").WithCause(err))
				return
			}
		}
		if err == nil && es != nil {
			if es.IsProxmox() && h.pveBulkAction(w, r, proj, es, req) {
				return
			}
			if es.IsTrueNAS() && req.Action == "LIST_SHARE_WARNINGS" {
				httpx.OK(w, map[string]any{"result": h.shareReachWarnings(r.Context(), proj, es)})
				return
			}
		}
	}
	httpx.OK(w, map[string]any{"result": []any{}})
}

type cloudActionRequest struct {
	Action string         `json:"action"`
	Type   string         `json:"type"`
	Data   map[string]any `json:"data"`
}

// Do not silently ignore maintenance fields beside data in the generic cloud envelope.
func accessEnvelope(body []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return err
	}
	for key := range fields {
		if err := reservedAccessField(key); err != nil {
			return err
		}
	}
	return nil
}

func reservedAccessField(key string) error {
	switch strings.ToLower(strings.ReplaceAll(key, "_", "")) {
	case "platformaccess", "platformaccesssource", "platformcidrs", "platformallowedcidrs", "clientallowedcidrs", "effectiveallowedcidrs", "loadbalancersourceranges":
		return fmt.Errorf("%s is read-only. Use allowedCidrs for your own addresses", key)
	}
	return nil
}

// The customer writes only allowedCidrs, including on a restore.
func reservedAccessFields(data map[string]any) error {
	for key, value := range data {
		if err := reservedAccessField(key); err != nil {
			return err
		}
		if nested, ok := value.(map[string]any); ok {
			if err := reservedAccessFields(nested); err != nil {
				return err
			}
		}
	}
	return nil
}

// Only database SET_BACKUP needs the original JSON number. A float64 round
// trip can turn a fraction just over the retention limit into exactly 30.
// Leave all other actions on the ordinary decoder (in particular parameters
// and sizes, whose adapters consume float64 values).
func decodeCloudAction(r io.Reader, resourceType string, req *cloudActionRequest) error {
	if resourceType != cloud.TypeDatabaseCluster && resourceType != cloud.TypeKubernetesCluster {
		return json.NewDecoder(r).Decode(req)
	}
	// Decode the entire envelope normally first. This preserves the existing
	// behavior on repeated data objects and rejects overflow even in nested
	// values. Re-read only when we need the exact numeric token.
	var body bytes.Buffer
	if err := json.NewDecoder(io.TeeReader(r, &body)).Decode(req); err != nil {
		return err
	}
	if err := accessEnvelope(body.Bytes()); err != nil {
		return err
	}
	if _, numeric := req.Data["retentionDays"].(float64); resourceType != cloud.TypeDatabaseCluster || req.Action != "SET_BACKUP" || !numeric {
		return nil
	}
	var exact cloudActionRequest
	dec := json.NewDecoder(&body)
	dec.UseNumber()
	if err := dec.Decode(&exact); err != nil {
		return err
	}
	req.Data["retentionDays"] = exact.Data["retentionDays"]
	return nil
}

func (h *Handler) refuseAction(ctx context.Context, proj *Project, serviceID string, cr *cloud.CloudResource, action string, data map[string]any) error {
	if proj.Deleting() {
		return ErrProjectDeleting
	}
	if proj.IsDisabled() && !allowedWhileDisabled(action, data) {
		return errProjectDisabled(proj)
	}
	if ordersMore(cr.Type, action, data) {
		// A provider that cannot be read is answered below, as for every action.
		if es, err := h.esSvc.Get(ctx, serviceID); err == nil && es.IsDisabled() {
			return errLocationOff
		}
	}
	return nil
}

// cloudAction handles POST /cloud/{resourceId}/action with
// {action, data}. The FE passes the cloudResource CACHE doc id (not the externalId), so the
// resource is resolved by FindByID and must be owned by the project. Provider-specific actions
// fork first (bucket settings, kamaji, dbaas, proxmox); the rest are ceph-s3 object actions.
func (h *Handler) cloudAction(w http.ResponseWriter, r *http.Request) {
	u, ok := h.principal(w, r)
	if !ok {
		return
	}
	proj, ok := h.project(w, r, u, rbac.ProjectCloudResourceManage)
	if !ok {
		return
	}
	if proj.Deleting() {
		h.fail(w, ErrProjectDeleting)
		return
	}
	svcID, err := h.resolveServiceID(r, proj)
	if err != nil {
		h.fail(w, err)
		return
	}
	if svcID == "" {
		h.fail(w, httpx.BadRequest("Project has no cloud service"))
		return
	}
	// §5: require an OWNED cache row before acting. A raw external id (not a cache doc) or a row
	// owned by another project must never become the action target — both READ and mutating actions
	// would otherwise run against an id with no project binding.
	resourceID := chi.URLParam(r, "resourceId")
	cr, err := h.ownedResource(r.Context(), resourceID, proj)
	if err != nil {
		h.fail(w, err)
		return
	}
	if cr == nil {
		h.fail(w, httpx.NotFound("Resource not found"))
		return
	}
	// The action targets THIS resource, so it must run against the service the resource actually lives on
	// — not whatever x-service-id the request happened to carry (a header-resolved service can point at
	// another provider of the project).
	if cr.ServiceID != "" {
		svcID = cr.ServiceID
	}
	externalID := cr.ExternalID
	var req cloudActionRequest
	if err := decodeCloudAction(r.Body, cr.Type, &req); err != nil {
		h.fail(w, httpx.BadRequest("invalid request body"))
		return
	}
	switch cloudActionName(req.Action, req.Data) {
	case "DOWNLOAD", "REMOTECONTROL", "SERIAL_CONSOLE":
		if !allowsUnscopedAccess(r.Context()) {
			h.fail(w, httpx.Forbidden("A project token cannot issue another pass."))
			return
		}
	}
	if err := h.refuseAction(r.Context(), proj, svcID, cr, req.Action, req.Data); err != nil {
		h.fail(w, err)
		return
	}

	// ceph-s3 bucket configuration + per-key grants (GET_SETTINGS, SET_VERSIONING, SET_QUOTA, …).
	// Handled first: they act on THIS bucket and already run against cr.ServiceID.
	audited := func(handle func(http.ResponseWriter) bool) bool {
		return runAudited(w, r.ProtoMajor, req.Action, handle, func() {
			h.cloudResourceAudit(u, proj, "CLOUD_RESOURCE_ACTION", req.Action, cr)
		})
	}
	if audited(func(w http.ResponseWriter) bool {
		return h.bucketSettingsAction(w, r, proj, svcID, externalID, req.Action, req.Data)
	}) {
		return
	}

	if cr.Type == cloud.TypeShare {
		if es, err := h.esSvc.Get(r.Context(), svcID); err == nil && es != nil && es.IsTrueNAS() {
			if audited(func(w http.ResponseWriter) bool { return h.shareAction(w, r, proj, es, cr, req.Action, req.Data) }) {
				return
			}
		}
		h.fail(w, httpx.BadRequest("Unknown share action"))
		return
	}
	if cr.Type == cloud.TypeDNSZone {
		if h.zoneAction(w, r, u, proj, cr, req.Action, req.Data) {
			return
		}
		h.fail(w, httpx.BadRequest("Unknown zone action"))
		return
	}

	// kamaji managed-k8s cluster actions (GET_KUBECONFIG, UPGRADE, SET_NODE_GROUPS) — same
	// act-on-THIS-resource rule, against the resource's own (kamaji) service.
	if cr.Type == cloud.TypeKubernetesCluster {
		if es, err := h.esSvc.Get(r.Context(), svcID); err == nil && es != nil {
			if audited(func(w http.ResponseWriter) bool { return h.kamajiAction(w, r, proj, es, cr, req.Action, req.Data) }) {
				return
			}
		}
	}

	// dbaas managed database actions (GET_CONNECTION_INFO, RESIZE, SCALE_REPLICAS, …).
	if cr.Type == cloud.TypeDatabaseCluster {
		if es, err := h.esSvc.Get(r.Context(), svcID); err == nil && es != nil {
			if audited(func(w http.ResponseWriter) bool { return h.dbaasAction(w, r, proj, es, cr, req.Action, req.Data) }) {
				return
			}
		}
	}

	// sandbox actions (EXEC, GET_LOGS, SET_TIMEOUT, SET_NETWORK, REFRESH), against the sandbox's own service.
	if cr.Type == cloud.TypeSandbox {
		if es, err := h.esSvc.Get(r.Context(), svcID); err == nil && es != nil {
			if audited(func(w http.ResponseWriter) bool { return h.sandboxAction(w, r, proj, es, cr, req.Action, req.Data) }) {
				return
			}
		}
		h.fail(w, httpx.BadRequest("Unknown sandbox action"))
		return
	}

	// proxmox: power/resize/rename/console — dispatched off the resource's own service.
	if es, err := h.esSvc.Get(r.Context(), svcID); err == nil && es != nil && es.IsProxmox() {
		if h.pveAction(w, r, u, proj, es, cr, req.Action, req.Data) {
			return
		}
		h.fail(w, httpx.BadRequest(fmt.Sprintf("action %q is not supported on a Proxmox provider", req.Action)))
		return
	}

	// An object action names its object: a missing or wrongly typed name never means "all of them".
	switch req.Action {
	case "DELETE_OBJECT", "UPDATE_OBJECT", "DOWNLOAD":
		if strAny(req.Data["objectName"]) == "" {
			h.fail(w, httpx.BadRequest("objectName is required"))
			return
		}
	case "CREATE_FOLDER":
		if strings.Trim(strAny(req.Data["folderName"]), "/") == "" {
			h.fail(w, httpx.BadRequest("folderName is required"))
			return
		}
	}

	// READ actions — return live data, no cache mutation.
	switch req.Action {
	case "LIST_OBJECTS":
		// Object-storage explore: the bucket's objects/folders.
		// data.folderName scopes to a sub-path. A store that does not answer is an error, never an empty bucket.
		cc, ok := h.tryTenantClient(r.Context(), proj, svcID)
		if !ok {
			httpx.Err(w, http.StatusServiceUnavailable, http.StatusServiceUnavailable, "cloud client not ready")
			return
		}
		objs, err := cc.ListBucketObjects(r.Context(), externalID, strAny(req.Data["folderName"]))
		if err != nil {
			h.failBucketFeature(w, err)
			return
		}
		httpx.OK(w, map[string]any{"result": objs})
		return
	case "IS_BUCKET_PUBLIC":
		// Object-storage: what a caller without a key can do. result is true for everything that is not proven private,
		// access says what and why. A store that does not answer is an error, never "private".
		cc, ok := h.tryTenantClient(r.Context(), proj, svcID)
		if !ok {
			httpx.Err(w, http.StatusServiceUnavailable, http.StatusServiceUnavailable, "cloud client not ready")
			return
		}
		h.answerBucketAccess(w, r, cc, externalID)
		return
	case "LIST_APIS":
		// Object-storage: the bucket's S3 access URLs (s3Apis).
		cc, ok := h.tryTenantClient(r.Context(), proj, svcID)
		if !ok {
			httpx.Err(w, http.StatusServiceUnavailable, http.StatusServiceUnavailable, "cloud client not ready")
			return
		}
		s3Apis, err := cc.BucketAPIs(r.Context(), externalID)
		if err != nil {
			h.failBucketFeature(w, err)
			return
		}
		httpx.OK(w, map[string]any{"result": map[string]any{"s3Apis": s3Apis}})
		return
	case "GET_WEBSITE":
		// Object-storage (ceph-s3 only): the bucket's static-website state
		// {enabled, indexDocument, errorDocument, url, publicObjects}.
		cc, ok := h.tryTenantClient(r.Context(), proj, svcID)
		if !ok {
			httpx.Err(w, http.StatusServiceUnavailable, http.StatusServiceUnavailable, "cloud client not ready")
			return
		}
		site, err := cc.GetBucketWebsite(r.Context(), externalID)
		if err != nil {
			h.failWebsite(w, err)
			return
		}
		httpx.OK(w, map[string]any{"result": site})
		return
	case "DOWNLOAD":
		// Object-storage: mint a short-lived download token (DOWNLOAD) + return its URL. The FE
		// opens result.url → GET /api/v1/download/{token} streams the object.
		if h.downloads == nil {
			h.fail(w, httpx.NewError(http.StatusServiceUnavailable, http.StatusServiceUnavailable, "download not configured"))
			return
		}
		objectName := strAny(req.Data["objectName"])
		if herr := objectNameErr(objectName); herr != nil {
			h.fail(w, herr)
			return
		}
		tok, err := h.downloads.Create(r.Context(), &cloud.CloudDownload{
			Type: cloud.DownloadTypeObject, ServiceID: svcID, ProjectID: proj.ID, ExternalID: externalID,
			Metadata: map[string]string{"objectName": objectName},
		})
		if err != nil {
			h.fail(w, err)
			return
		}
		h.cloudResourceAudit(u, proj, "CLOUD_RESOURCE_ACTION", req.Action, cr)
		url := strings.TrimRight(h.apiBaseURL, "/") + "/api/v1/download/" + tok.ID
		httpx.OK(w, map[string]any{"result": map[string]any{"url": url}})
		return
	case "CREATE_FOLDER":
		// Object-storage: create a pseudo-folder marker (createFolder). The
		// FE sends data.folderName. noContent → empty result.
		folderName := strings.TrimSuffix(strAny(req.Data["folderName"]), "/")
		if herr := objectNameErr(folderName); herr != nil {
			h.fail(w, herr)
			return
		}
		cc, ok := h.tryTenantClient(r.Context(), proj, svcID)
		if !ok {
			httpx.Err(w, http.StatusServiceUnavailable, http.StatusServiceUnavailable, "cloud client not ready")
			return
		}
		if err := cc.CreateFolder(r.Context(), externalID, folderName); err != nil {
			h.failBucketFeature(w, err)
			return
		}
		h.cloudResourceAudit(u, proj, "CLOUD_RESOURCE_ACTION", req.Action, cr)
		httpx.OK(w, map[string]any{"result": map[string]any{}})
		return
	case "ENABLE_WEBSITE":
		// Object-storage (ceph-s3 only): serve the bucket as a static website.
		// data{indexDocument?, errorDocument?} (index defaults to index.html).
		// ⚠ This ALSO makes every object in the bucket anonymously readable (bucket policy on
		// s3:GetObject) — the result carries publicObjects:true so the UI states it plainly.
		cc, ok := h.tryTenantClient(r.Context(), proj, svcID)
		if !ok {
			httpx.Err(w, http.StatusServiceUnavailable, http.StatusServiceUnavailable, "cloud client not ready")
			return
		}
		site, err := cc.EnableBucketWebsite(r.Context(), externalID,
			strAny(req.Data["indexDocument"]), strAny(req.Data["errorDocument"]))
		if err != nil {
			h.failWebsite(w, err)
			return
		}
		h.cloudResourceAudit(u, proj, "CLOUD_RESOURCE_ACTION", req.Action, cr)
		httpx.OK(w, map[string]any{"result": site})
		return
	case "DISABLE_WEBSITE":
		// Object-storage (ceph-s3 only): stop serving the website AND remove the public-read policy.
		cc, ok := h.tryTenantClient(r.Context(), proj, svcID)
		if !ok {
			httpx.Err(w, http.StatusServiceUnavailable, http.StatusServiceUnavailable, "cloud client not ready")
			return
		}
		if err := cc.DisableBucketWebsite(r.Context(), externalID); err != nil {
			h.failWebsite(w, err)
			return
		}
		h.cloudResourceAudit(u, proj, "CLOUD_RESOURCE_ACTION", req.Action, cr)
		httpx.OK(w, map[string]any{"result": &client.BucketWebsite{}})
		return
	case "DELETE_OBJECT":
		// Object-storage: delete the object with exactly this name, or with a final "/" the folder and what is
		// under it. Then refresh the bucket's size/count cache. No objectNameErr here: an object that an S3 client
		// gave an odd name must stay deletable. The empty name is refused above.
		cc, ok := h.tryTenantClient(r.Context(), proj, svcID)
		if !ok {
			httpx.Err(w, http.StatusServiceUnavailable, http.StatusServiceUnavailable, "cloud client not ready")
			return
		}
		if err := cc.DeleteBucketObject(r.Context(), externalID, strAny(req.Data["objectName"])); err != nil {
			h.failBucketFeature(w, err)
			return
		}
		h.cloudResourceAudit(u, proj, "CLOUD_RESOURCE_ACTION", req.Action, cr)
		h.refreshBucketCache(r.Context(), cc, cr)
		httpx.OK(w, map[string]any{"result": map[string]any{}})
		return
	case "UPDATE_OBJECT":
		// Object-storage: update an object's metadata (UPDATE_OBJECT). Returns the refreshed cr.
		objectName := strAny(req.Data["objectName"])
		if herr := objectNameErr(objectName); herr != nil {
			h.fail(w, herr)
			return
		}
		cc, ok := h.tryTenantClient(r.Context(), proj, svcID)
		if !ok {
			httpx.Err(w, http.StatusServiceUnavailable, http.StatusServiceUnavailable, "cloud client not ready")
			return
		}
		if err := cc.UpdateBucketObject(r.Context(), externalID, objectName, strMap(req.Data["metadata"])); err != nil {
			h.failBucketFeature(w, err)
			return
		}
		h.cloudResourceAudit(u, proj, "CLOUD_RESOURCE_ACTION", req.Action, cr)
		h.refreshBucketCache(r.Context(), cc, cr)
		httpx.OK(w, map[string]any{"result": bucketResult(cr)})
		return
	case "UPDATE_BUCKET_METADATA":
		// Object-storage: update the bucket's metadata (UPDATE_BUCKET_METADATA). Returns cr.
		cc, ok := h.tryTenantClient(r.Context(), proj, svcID)
		if !ok {
			httpx.Err(w, http.StatusServiceUnavailable, http.StatusServiceUnavailable, "cloud client not ready")
			return
		}
		if err := cc.UpdateBucketMetadata(r.Context(), externalID, strMap(req.Data["metadata"])); err != nil {
			h.fail(w, err)
			return
		}
		h.cloudResourceAudit(u, proj, "CLOUD_RESOURCE_ACTION", req.Action, cr)
		h.refreshBucketCache(r.Context(), cc, cr)
		httpx.OK(w, map[string]any{"result": bucketResult(cr)})
		return
	case "MAKE_BUCKET_PUBLIC", "MAKE_BUCKET_PRIVATE":
		// Object-storage: let everybody read the objects, or close the bucket for every caller without a key. The answer is
		// the access read back from the store, as IS_BUCKET_PUBLIC gives it.
		cc, ok := h.tryTenantClient(r.Context(), proj, svcID)
		if !ok {
			httpx.Err(w, http.StatusServiceUnavailable, http.StatusServiceUnavailable, "cloud client not ready")
			return
		}
		acl := ""
		if req.Action == "MAKE_BUCKET_PUBLIC" {
			acl = "public-read"
		}
		if err := cc.SetBucketRead(r.Context(), externalID, acl); err != nil {
			h.failBucketFeature(w, err)
			return
		}
		h.cloudResourceAudit(u, proj, "CLOUD_RESOURCE_ACTION", req.Action, cr)
		h.answerBucketAccess(w, r, cc, externalID)
		return
	case "GET_OBJECT_ACL", "UPDATE_OBJECT_ACL", "GENERATE_TEMP_URL":
		// Per-object ACLs and presigned temp URLs are not implemented → 501.
		httpx.Err(w, http.StatusNotImplemented, http.StatusNotImplemented, "object ACL / temp-url is not supported on this object store")
		return
	}

	h.fail(w, httpx.BadRequest(fmt.Sprintf("action %q is not supported", req.Action)))
}

// cloudObjectDownload resolves a download token
// (whitelisted — the token IS the auth, no bearer) → streams the cloud object's bytes (the
// object-store DOWNLOAD action).
func (h *Handler) cloudObjectDownload(w http.ResponseWriter, r *http.Request) {
	if h.downloads == nil {
		h.fail(w, httpx.NotFound("Download not found"))
		return
	}
	tok, err := h.downloads.ByID(r.Context(), chi.URLParam(r, "token"))
	if err != nil {
		h.fail(w, err)
		return
	}
	if tok == nil {
		h.fail(w, httpx.NotFound("Download not found"))
		return
	}
	proj, err := h.svc.GetProjectByID(r.Context(), tok.ProjectID)
	if err != nil || proj == nil {
		h.fail(w, httpx.NotFound("Download not found"))
		return
	}
	cc, ok := h.tryTenantClient(r.Context(), proj, tok.ServiceID)
	if !ok {
		httpx.Err(w, http.StatusServiceUnavailable, http.StatusServiceUnavailable, "cloud client not ready")
		return
	}
	switch tok.Type {
	case cloud.DownloadTypeObject:
		objectName := tok.Metadata["objectName"]
		obj, err := cc.OpenObject(r.Context(), tok.ExternalID, objectName)
		if err != nil {
			h.failBucketFeature(w, err)
			return
		}
		defer obj.Body.Close()
		streamObject(w, obj, objectName)
	default:
		h.fail(w, httpx.NewError(http.StatusNotImplemented, http.StatusNotImplemented, "download type not supported"))
	}
}

// streamObject copies an object to the client as it is read from the store, never whole into memory: the route is
// reached with a token alone, and an object is as large as its bucket's quota allows.
func streamObject(w http.ResponseWriter, obj *client.ObjectStream, objectName string) {
	fn := objectName
	if i := strings.LastIndex(fn, "/"); i >= 0 {
		fn = fn[i+1:]
	}
	w.Header().Set("Content-Type", obj.ContentType)
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": fn}))
	if obj.Size >= 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(obj.Size, 10))
	}
	// An error from here on is a client that went away or a store that stopped: the status is sent, and the short
	// body against the Content-Length tells the client.
	_, _ = io.Copy(w, obj.Body)
}

// consoleWebsocketURL builds the PUBLIC endpoint the browser's noVNC client connects to.
// apiBaseURL is http(s); noVNC requires a ws(s) scheme.
func (h *Handler) consoleWebsocketURL(token string) string {
	base := strings.TrimRight(h.apiBaseURL, "/")
	switch {
	case strings.HasPrefix(base, "https://"):
		base = "wss://" + strings.TrimPrefix(base, "https://")
	case strings.HasPrefix(base, "http://"):
		base = "ws://" + strings.TrimPrefix(base, "http://")
	}
	return base + "/api/v1/console/" + token + "/websockify"
}

// consoleBackend validates a PVE vncwebsocket URL (port + vncticket query, see pve.Console) and
// normalises it to the transport's scheme: ReverseProxy dials http(s) and performs the Upgrade
// itself, so ws(s) maps to http(s). Anything else is refused rather than proxied.
func consoleBackend(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("console: unparseable console url %q", raw)
	}
	scheme := u.Scheme
	switch scheme {
	case "http", "https":
	case "ws":
		scheme = "http"
	case "wss":
		scheme = "https"
	default:
		return nil, fmt.Errorf("console: unsupported console url scheme %q", u.Scheme)
	}
	if u.Query().Get("vncticket") == "" {
		return nil, fmt.Errorf("console: console url carries no vncticket")
	}
	return &url.URL{Scheme: scheme, Host: u.Host, Path: u.Path, RawQuery: u.RawQuery}, nil
}

// consoleRecheck is how often an open console asks consoleAllowed again.
var consoleRecheck = 15 * time.Second

// consoleAllowed reports whether the person a console token was given to could get one now (cloudAction). A database that
// does not answer is an error after 5 seconds.
func (h *Handler) consoleAllowed(ctx context.Context, tok *cloud.CloudDownload) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if u, err := h.users.Live(ctx, tok.Metadata[consoleSub]); err != nil || u == nil {
		return false, err
	}
	p, err := h.svc.repo.FindByID(ctx, tok.ProjectID)
	if err != nil || p == nil || p.Deleting() || p.IsDisabled() {
		return false, err
	}
	return h.policy.HasProjectPermission(ctx, tok.Metadata[consoleSub], p, rbac.ProjectCloudResourceManage)
}

// cloudConsoleProxy reverse-proxies the console WebSocket to the PVE node. Whitelisted — the
// console token IS the auth (same model as the download route: a bearer header cannot ride on a
// WebSocket handshake). This is what keeps the PVE API OFF the public internet: the browser only
// ever talks to ProxCloud. httputil.ReverseProxy carries the HTTP/1.1
// Upgrade through natively. The session ends when the person it was opened for may no longer open one.
func (h *Handler) cloudConsoleProxy(w http.ResponseWriter, r *http.Request) {
	if h.downloads == nil {
		h.fail(w, httpx.NotFound("Console not found"))
		return
	}
	tok, err := h.downloads.ByID(r.Context(), chi.URLParam(r, "token"))
	if err != nil {
		h.fail(w, err)
		return
	}
	// Type check keeps a download token from being replayed as a console token (and vice versa).
	if tok == nil || tok.Type != cloud.DownloadTypeConsole {
		h.fail(w, httpx.NotFound("Console not found"))
		return
	}
	if ok, err := h.consoleAllowed(r.Context(), tok); err != nil {
		h.fail(w, httpx.AccessUnchecked(err))
		return
	} else if !ok {
		h.fail(w, httpx.NotFound("Console not found"))
		return
	}
	backend, err := consoleBackend(tok.Metadata["consoleUrl"])
	if err != nil {
		slog.Warn("console token carries an unusable console url", "err", err)
		httpx.Err(w, http.StatusBadGateway, http.StatusBadGateway, "console backend unavailable")
		return
	}
	// The PVE console backend needs the provider's API-token header on the upgrade
	// request and (usually) its pinned self-signed TLS — resolved fresh here, never
	// persisted in the token.
	es, eerr := h.esSvc.Get(r.Context(), tok.ServiceID)
	if eerr != nil || es == nil || !es.IsProxmox() {
		httpx.Err(w, http.StatusBadGateway, http.StatusBadGateway, "console backend unavailable")
		return
	}
	cfg := es.PVEConfig()
	// The link keeps the address the provider had when it was made. The token goes only to those it has now.
	if !slices.ContainsFunc(cfg.Endpoints(), func(e string) bool {
		u, err := url.Parse(e)
		return err == nil && u.Scheme == backend.Scheme && strings.EqualFold(u.Host, backend.Host)
	}) {
		h.fail(w, httpx.NotFound("Console not found"))
		return
	}
	backendAuth := pve.AuthHeaderFor(cfg)
	transport := &http.Transport{TLSClientConfig: pve.TLSConfigFor(cfg), IdleConnTimeout: 90 * time.Second}
	proxy := &httputil.ReverseProxy{
		Transport: transport,
		Director: func(req *http.Request) {
			req.URL.Scheme, req.URL.Host = backend.Scheme, backend.Host
			req.URL.Path, req.URL.RawQuery = backend.Path, backend.RawQuery
			req.Host = backend.Host
			// The console token in the URL is the ONLY intended credential. This endpoint shares an
			// origin with the API, so the browser attaches its ProxCloud cookies to the handshake —
			// never forward the caller's session/bearer down to the PVE node.
			for _, h := range []string{"Authorization", "Cookie", "X-Api-Key"} {
				req.Header.Del(h)
			}
			req.Header.Set("Authorization", backendAuth)
			// Present as same-origin so the backend never has to allow-list the ProxCloud hostname.
			req.Header.Set("Origin", backend.Scheme+"://"+backend.Host)
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			slog.Warn("console proxy failed", "err", err)
			httpx.Err(w, http.StatusBadGateway, http.StatusBadGateway, "console backend unavailable")
		},
	}
	if user := tok.Metadata[consoleTermUser]; user != "" {
		// A serial session opens with "<user>:<ticket>\n". The proxy sends it before relaying anything of the
		// browser's, so the platform's PVE user never reaches the tenant.
		open := wsClientFrame([]byte(user + ":" + backend.Query().Get("vncticket") + "\n"))
		proxy.ModifyResponse = func(res *http.Response) error {
			if res.StatusCode != http.StatusSwitchingProtocols {
				return nil
			}
			conn, ok := res.Body.(io.Writer)
			if !ok {
				return errors.New("console: backend connection is not writable")
			}
			_, err := conn.Write(open)
			return err
		}
	}
	// The end of ctx closes both sides of the relay. So does a check that fails: nothing is relayed for a person whose
	// permission is not known. They open the console again from the server's page.
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	go func() {
		for tick := time.Tick(consoleRecheck); ; {
			select {
			case <-ctx.Done():
				return
			case <-tick:
				if ok, err := h.consoleAllowed(ctx, tok); err != nil || !ok {
					if err != nil && ctx.Err() == nil {
						slog.Warn("console closed: the permission could not be checked", "err", err)
					}
					cancel()
					return
				}
			}
		}
	}()
	proxy.ServeHTTP(w, r.WithContext(ctx))
}

// wsClientFrame is payload as one masked binary WebSocket frame, the way a browser sends it (RFC 6455 §5.2).
func wsClientFrame(payload []byte) []byte {
	b := []byte{0x82}
	switch n := len(payload); {
	case n < 126:
		b = append(b, 0x80|byte(n))
	case n < 1<<16:
		b = append(b, 0x80|126, byte(n>>8), byte(n))
	default:
		b = binary.BigEndian.AppendUint64(append(b, 0x80|127), uint64(n))
	}
	var key [4]byte
	_, _ = rand.Read(key[:])
	b = append(b, key[:]...)
	for i, c := range payload {
		b = append(b, c^key[i%4])
	}
	return b
}

// uploadStall is how long the sender of a bucket object or a build context may send nothing. The upload as a whole has no limit: a large
// object over a slow line takes hours.
var uploadStall = 2 * time.Minute

// steadyBody ends an upload whose sender sends no byte for uploadStall.
type steadyBody struct {
	io.Reader
	ctl     *http.ResponseController
	stalled atomic.Bool // the server also cancels the request then, which hides the reason from the store client's error
}

func (b *steadyBody) Read(p []byte) (int, error) {
	_ = b.ctl.SetReadDeadline(time.Now().Add(uploadStall))
	n, err := b.Reader.Read(p)
	if err == io.EOF { // the store may work on a large object for longer
		_ = b.ctl.SetReadDeadline(time.Time{})
	} else if errors.Is(err, os.ErrDeadlineExceeded) {
		b.stalled.Store(true)
	}
	return n, err
}

// cloudUploadBucketFile streams the raw request body into a bucket object (?objectName=).
func (h *Handler) cloudUploadBucketFile(w http.ResponseWriter, r *http.Request) {
	u, ok := h.principal(w, r)
	if !ok {
		return
	}
	proj, ok := h.project(w, r, u, rbac.ProjectCloudResourceManage)
	if !ok {
		return
	}
	if err := refuseNewUsage(proj); err != nil {
		h.fail(w, err)
		return
	}
	cr, _ := h.cloud.FindByID(r.Context(), chi.URLParam(r, "resourceId"))
	if cr == nil || cr.ProjectID != proj.ID {
		h.fail(w, httpx.NotFound("Resource not found"))
		return
	}
	objectName := r.URL.Query().Get("objectName")
	if herr := objectNameErr(objectName); herr != nil {
		h.fail(w, herr)
		return
	}
	if r.ContentLength < 0 {
		h.fail(w, httpx.BadRequest("Content-Length header is required for bucket object uploads"))
		return
	}
	cc, ok := h.tryTenantClient(r.Context(), proj, cr.ServiceID)
	if !ok {
		httpx.Err(w, http.StatusServiceUnavailable, http.StatusServiceUnavailable, "cloud client not ready")
		return
	}
	body := &steadyBody{Reader: r.Body, ctl: http.NewResponseController(w)}
	if err := cc.UploadBucketObject(r.Context(), cr.ExternalID, objectName, r.Header.Get("Content-Type"), r.ContentLength, body); err != nil {
		if body.stalled.Load() {
			err = httpx.NewError(http.StatusRequestTimeout, http.StatusRequestTimeout, "The upload sent no data for too long and was stopped. Nothing was stored; try again")
		}
		h.failBucketFeature(w, err)
		return
	}
	h.refreshBucketCache(r.Context(), cc, cr)
	h.cloudResourceAudit(u, proj, "CLOUD_RESOURCE_ACTION", "UPLOAD_OBJECT", cr)
	w.WriteHeader(http.StatusNoContent)
}

// strAny coerces a free-form JSON value to a string ("" when not a string).
func strAny(v any) string { s, _ := v.(string); return s }

// strMap coerces a free-form JSON object into a map[string]string (stringifying scalar values),
// for the object/bucket metadata maps the FE sends in action data.
func strMap(v any) map[string]string {
	m, ok := v.(map[string]any)
	if !ok {
		return map[string]string{}
	}
	out := make(map[string]string, len(m))
	for k, val := range m {
		out[k] = strAny(val)
	}
	return out
}

// refreshBucketCache updates usage after a mutation without reading bucket settings.
func (h *Handler) refreshBucketCache(ctx context.Context, cc *client.Client, cr *cloud.CloudResource) {
	h.refreshBucket(ctx, cr, cc.GetBucket)
}

// refreshBucket updates the bucket cache on a best-effort basis and reports a live
// object-lock readback when readBucket observed one before cached fallback was applied.
func (h *Handler) refreshBucket(ctx context.Context, cr *cloud.CloudResource, readBucket func(context.Context, string) (map[string]any, error)) (locked, liveLock bool) {
	if cr == nil || h.cloud == nil {
		return false, false
	}
	// An upload may have taken a long time. Keep changes made during it, but never
	// let a count saved after this read began certify an earlier size.
	before, err := h.cloud.FindByID(ctx, cr.ID)
	if err != nil || before == nil || before.ProjectID != cr.ProjectID || before.ServiceID != cr.ServiceID || before.ExternalID != cr.ExternalID {
		return false, false
	}
	b, err := readBucket(ctx, cr.ExternalID)
	if err != nil || b == nil {
		return false, false
	}
	locked, liveLock = b["objectLockEnabled"].(bool)
	if b["bucketName"] != cr.ExternalID {
		liveLock = false
	}
	delete(b, "objectLockReadback")
	client.KeepLastUsage(before.Data, b)
	next := *before
	next.Data = b
	if saved, err := h.cloud.UpdateIfUnchanged(ctx, before, &next); err == nil && saved {
		*cr = next
		return locked, liveLock
	}
	if latest, err := h.cloud.FindByID(ctx, cr.ID); err == nil && latest != nil && latest.ProjectID == cr.ProjectID {
		*cr = *latest
		if latest.ServiceID == cr.ServiceID && latest.ExternalID == cr.ExternalID {
			return locked, liveLock
		}
	}
	return false, false
}

// bucketResult returns the cached resource for an action that yields the updated resource;
// empty object when the bucket isn't cached.
func bucketResult(cr *cloud.CloudResource) any {
	if cr == nil {
		return map[string]any{}
	}
	return *cr
}

// wholeField reads a whole number that a request gives: 0 when it is absent or null, else 400 with its name for
// anything else than a whole number (1.5, "2", a value past int). 10.0 is 10. intAny is for stored values only: it cuts.
func wholeField(v any, name string) (int, *httpx.HTTPError) {
	switch n := v.(type) {
	case nil:
		return 0, nil
	case int:
		return n, nil
	case float64:
		if n == math.Trunc(n) && math.Abs(n) <= 1<<53 {
			return int(n), nil
		}
	}
	return 0, httpx.BadRequest(name + " must be a whole number")
}

// intAny coerces a stored JSON number to an int (0 when not numeric).
func intAny(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case int64:
		return int(n)
	case json.Number:
		i, _ := n.Int64()
		return int(i)
	}
	return 0
}

// strSlice coerces a free-form JSON array to a []string (nil when not an array of strings).
func strSlice(v any) []string {
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(arr))
	for _, e := range arr {
		if s, ok := e.(string); ok {
			out = append(out, s)
		}
	}
	return out
}
