package admin

// externalservicemut.go serves the MUTATIONS of the external-service surface
// (/api/v1/admin/service). The reads (serviceList / serviceByID / projectServices) live in
// handler.go and the live provider reads (os-images, os-flavors, volume/types, regions,
// public-networks, gpu-info …) in cloudadmin.go; none of those is re-registered here.
//
// Flow:
//
//	POST /object-store/test   = check an object-store endpoint and admin key, storing nothing
//	POST /{id}/object-store/test = the same check on a stored row, with its stored key
//	POST /{id}/test-dns       = ask a stored PowerDNS provider, its name servers and its resolvers
//	create(es)                = persist the operator-supplied doc (secret encrypted). Live validation only for a
//	                            PUBLIC ceph-s3 row and for a further Proxmox provider (proxmoxproviders.go); for others
//	                            the Connection tab's Test button probes the provider
//	update(id,es)             = look up → merge connection fields → save (same checks when the connection changed)
//	delete(id)                = in-use guards (project/user/cloudResource → exact 400s)
//	                            THEN look up (404 if absent) → delete
//	PUT /{id}/update          = look up (404 if absent) → same merge → save
//	the field-set PUTs        = look up (404 if absent) → mutate one stored config field → save:
//	    /{id}/quota               config.provisioning.quota = body
//	    /{id}/features            config.features = body (+ enabledConsoleTypes when present)
//	    /{id}/configuration       name, status
//	    /{id}/metrics-config      config.metrics (+ encrypted prometheus credentials)
//	PUT /{id}/attach-policy and /{id}/nvidia-driver = one key of config, written alone
//	PUT /{id}/gpu-node-groups = config.cluster.gpuNodeGroups: true where it is absent
//
// The externalService doc carries `secret` (provider credentials, encrypted at rest); every
// response that returns the doc strips it via shapeExternalService (handler.go).
//
// Mutations gate on ADMIN_SERVICE_MANAGE (admin:service:manage). Audit events are also written
// — deferred this pass (// TODO(audit)).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/mutex-solutions/proxcloud/internal/cloud/client"
	"github.com/mutex-solutions/proxcloud/internal/cloud/metrics"
	"github.com/mutex-solutions/proxcloud/internal/cloud/powerdns"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
	"github.com/mutex-solutions/proxcloud/internal/templateupdates"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

const externalServiceManagePerm = "admin:service:manage"

const externalServiceCollection = "externalService"

// routeExternalServiceMut registers ONLY the external-service mutation routes. The {id} param
// name reuses the one handler.go already uses on /service/{id} and its sub-paths (chi requires a
// single param name at a given path position).
func (h *Handler) routeExternalServiceMut(r chi.Router) {
	r.Post("/service", h.externalServiceCreate)
	r.Post("/service/object-store/test", h.objectStoreTest)
	r.Post("/service/{id}/object-store/test", h.objectStoreTestStored)
	r.Post("/service/{id}/test-dns", h.dnsTestStored)
	r.Get("/service/{id}/peer-fence", h.providerPeerFence)
	r.Put("/service/{id}/peer-fence", h.providerPeerFence)
	r.Get("/service/{id}/peering", h.providerPeering)
	r.Put("/service/{id}/peering", h.providerPeering)
	r.Post("/service/{id}/peering/drain", h.providerPeering)
	r.Post("/service/{id}/peering/command", h.peeringTunnel)
	r.Post("/service/{id}/peering/apply", h.peeringTunnel)
	r.Put("/service/{id}", h.externalServiceUpdate)
	r.Delete("/service/{id}", h.externalServiceDelete)
	// the no-provision re-save (PUT /{id}/update) — get-or-404 then merge + resave.
	r.Put("/service/{id}/update", h.externalServiceUpdateNoProvision)
	// field-set PUTs — persist one stored config field, then return the shaped doc.
	r.Put("/service/{id}/quota", h.externalServiceUpdateQuota)
	r.Put("/service/{id}/features", h.externalServiceUpdateFeatures)
	r.Put("/service/{id}/configuration", h.externalServiceUpdateConfiguration)
	// config.attachToNewProjects only (the rest of config is kept as stored).
	r.Put("/service/{id}/attach-policy", h.externalServiceUpdateAttachPolicy)
	r.Put("/service/{id}/offer", h.externalServiceOffer)
	// config.nvidiaDriver.geforce only.
	r.Put("/service/{id}/nvidia-driver", h.externalServiceUpdateNvidiaDriver)
	// config.cluster.gpuNodeGroups only, where it is absent.
	r.Put("/service/{id}/gpu-node-groups", h.externalServiceGPUNodeGroups)
	// usage-metrics source (prometheus | none) + prometheus connection config; the
	// POST probes the configured prometheus endpoint live (metricstest.go).
	r.Put("/service/{id}/metrics-config", h.externalServiceUpdateMetricsConfig)
	r.Post("/service/{id}/metrics-test", h.externalServiceMetricsTest)
	h.routeSandboxProvider(r)
}

// serviceNotFoundErr is the 404 returned when a service id is not found
// ("Service not found: %s", interpolated, no trailing space). All the field-set PUTs (and PUT
// /{id}/update) resolve the doc by id → this 404 when absent.
func serviceNotFoundErr(id string) *httpx.HTTPError {
	return httpx.NotFound(fmt.Sprintf("Service not found: %s", id))
}

// kamajiRemovedKeysErr refuses a kamaji config that still sets a key of the tenant-side proxmox-csi controller, so an
// operator learns it no longer does anything instead of finding out from a cluster without volumes.
func kamajiRemovedKeysErr(cfg map[string]any) *httpx.HTTPError {
	if cfg["provider"] != "kamaji" {
		return nil
	}
	keys := externalservice.KamajiRemovedKeys(cfg)
	if len(keys) == 0 {
		return nil
	}
	return httpx.BadRequest("config.cluster." + strings.Join(keys, ", config.cluster.") + " no longer exist: tenant block " +
		"volumes go through the CSI gateway and no PVE address is given to tenants. Remove them from the cluster block " +
		"and send it again (docs/managed-k8s.md)")
}

// kamajiClusterErr refuses a kamaji cluster block whose worker repair or worker firewall value cannot be used: read as
// sent, a 30 second startup timeout deletes machines that are still cloning, and "yes" for the firewall means off.
// It also refuses a new allowedCidrs entry Kubernetes 1.36 would refuse (storedCluster: the block being replaced, nil
// on a create).
func kamajiClusterErr(cfg map[string]any, storedCluster any) *httpx.HTTPError {
	if cfg["provider"] != "kamaji" {
		return nil
	}
	if problems := externalservice.KamajiClusterProblems(cfg); len(problems) > 0 {
		return httpx.BadRequest(strings.Join(problems, ". "))
	}
	if err := externalservice.KamajiAllowedCIDRsErr(cfg, storedCluster); err != nil {
		return httpx.BadRequest(err.Error())
	}
	cl, _ := cfg["cluster"].(map[string]any)
	if v, ok := cl["proxmoxServiceId"]; ok {
		if _, text := v.(string); !text {
			return httpx.BadRequest(`config.cluster.proxmoxServiceId must be the id of a Proxmox provider, or "" for none`)
		}
	}
	return nil
}

// kamajiLoadBalancerErr checks config.cluster.loadBalancer when a save sets or changes it: an active flavor, and a
// public network with a gateway on a plain bridge (two appliances cannot share an address on an SDN vnet) on the
// workers' compute provider: config.cluster.proxmoxServiceId, or every Proxmox provider that lists it when that is
// empty. A block the save leaves as stored is not checked again.
func (h *Handler) kamajiLoadBalancerErr(ctx context.Context, cfg map[string]any, storedCluster any) *httpx.HTTPError {
	if cfg["provider"] != "kamaji" {
		return nil
	}
	cl, _ := cfg["cluster"].(map[string]any)
	lb, _ := cl["loadBalancer"].(map[string]any)
	old, _ := storedCluster.(map[string]any)
	if lb == nil || reflect.DeepEqual(lb, old["loadBalancer"]) {
		return nil
	}
	bad := func(msg string) *httpx.HTTPError { return httpx.BadRequest("config.cluster.loadBalancer: " + msg) }
	netID, flavorID := str(lb["publicNetworkId"]), str(lb["flavorId"])
	if h.pveFlavors != nil {
		if fl, err := h.pveFlavors.Get(ctx, flavorID); err != nil || fl == nil || !fl.Active {
			return bad("flavor " + flavorID + " is not an active flavor")
		}
	}
	if h.esSvc == nil {
		return nil
	}
	var computes []externalservice.ExternalService
	id := str(cl["proxmoxServiceId"])
	if old != nil && id == str(old["proxmoxServiceId"]) { // the save may change it by the address
		var err error
		if id, _, err = h.movedKamajiCompute(ctx, map[string]any{"cluster": old}, cfg); err != nil {
			return bad("the providers cannot be read: " + err.Error())
		}
	}
	if id != "" {
		es, err := h.esSvc.Get(ctx, id)
		if err != nil {
			return bad("the compute provider " + id + " cannot be read: " + err.Error())
		}
		computes = append(computes, *es)
	} else {
		all, err := h.esSvc.List(ctx)
		if err != nil {
			return bad("the providers cannot be read: " + err.Error())
		}
		computes = all
	}
	found := false
	for i := range computes {
		es := &computes[i]
		if !es.IsProxmox() {
			continue
		}
		for _, pn := range es.PVENetworkConfig().PublicNetworks {
			if pn.ID != netID {
				continue
			}
			found = true
			if pn.Gateway == "" {
				return bad("public network " + netID + " of provider " + es.ID + " has no gateway, which a load balancer's address needs")
			}
			if h.pveFor == nil {
				continue
			}
			ps, err := h.pveFor(es)
			if err != nil {
				return bad("provider " + es.ID + " cannot be reached to check public network " + netID + ": " + err.Error())
			}
			if _, vnet, err := ps.SDNZoneOf(ctx, pn.ID); err != nil {
				return bad("provider " + es.ID + " cannot be reached to check public network " + netID + ": " + err.Error())
			} else if vnet {
				return bad("public network " + netID + " is an SDN vnet on provider " + es.ID + ", and the two appliances of a balancer cannot share an address there: use a plain bridge")
			}
		}
	}
	if !found {
		return bad("no Proxmox provider of the workers has public network " + netID)
	}
	return nil
}

// kamajiCompute is config.cluster.proxmoxServiceId of a provider's config.
func kamajiCompute(cfg map[string]any) string {
	cl, _ := cfg["cluster"].(map[string]any)
	return str(cl[externalservice.ProxmoxServiceIDKey])
}

// kamajiComputeErr refuses a config.cluster.proxmoxServiceId that names no Proxmox provider. Only under
// externalservice.PVEProvidersLock.
func (h *Handler) kamajiComputeErr(ctx context.Context, cfg map[string]any) error {
	id := kamajiCompute(cfg)
	if cfg["provider"] != "kamaji" || id == "" || h.esSvc == nil {
		return nil
	}
	es, err := h.esSvc.Get(ctx, id)
	if err != nil {
		return httpx.BadRequest("config.cluster.proxmoxServiceId: the provider " + id + " cannot be read: " + err.Error())
	}
	if !es.IsProxmox() {
		return httpx.BadRequest("config.cluster.proxmoxServiceId: " + es.Name + " is not a Proxmox provider")
	}
	return nil
}

// movedKamajiCompute is the Proxmox provider of the Kubernetes provider config cfg that is about to replace stored and says
// nothing about it: the one stored names, or where the Proxmox API address changes (moved) the one that has the new address,
// "" when that cannot be told. A name that outlived its address would give a cluster tokens of one Proxmox and the address
// of another.
func (h *Handler) movedKamajiCompute(ctx context.Context, stored, cfg map[string]any) (id string, moved bool, err error) {
	id = kamajiCompute(stored)
	was, _ := stored["cluster"].(map[string]any)
	block, _ := cfg["cluster"].(map[string]any)
	if cfg["provider"] != "kamaji" || h.esSvc == nil || externalservice.SamePVEAddress(str(was["pveApiUrl"]), str(block["pveApiUrl"])) {
		return id, false, nil
	}
	id, err = h.esSvc.KamajiComputeMoved(ctx, &externalservice.ExternalService{Config: cfg}, id)
	return id, true, err
}

// newKubernetes returns how to store a new Kubernetes provider: the Proxmox provider it belongs to goes in with it when it
// names none and that can be told, and one that it names is there when it is stored.
func (h *Handler) newKubernetes(cfg map[string]any, insert func(context.Context) error) func(context.Context) error {
	return func(ctx context.Context) error {
		return h.compared(ctx, func(ctx context.Context) error {
			if cl, _ := cfg["cluster"].(map[string]any); cl != nil && kamajiCompute(cfg) == "" {
				id, err := h.esSvc.KamajiComputeFor(ctx, &externalservice.ExternalService{Config: cfg})
				if err != nil {
					return err
				}
				if id != "" {
					cl[externalservice.ProxmoxServiceIDKey] = id
				}
			}
			if err := h.kamajiComputeErr(ctx, cfg); err != nil {
				return err
			}
			return insert(ctx)
		})
	}
}

// externalServiceCreate persists the operator-supplied doc (secret encrypted). Only a PUBLIC ceph-s3 row is checked
// live (checkPublicCeph); others are exercised by the detail page's Test connection and the live provider reads.
func (h *Handler) externalServiceCreate(w http.ResponseWriter, r *http.Request) {
	if !h.require(w, r, externalServiceManagePerm) {
		return
	}
	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		httpx.WriteError(w, httpx.BadRequest("Invalid request body"))
		return
	}
	cfg, _ := body["config"].(map[string]any)
	delete(cfg, externalservice.PVESDNReloadFailuresKey)
	if cfg[platformlife.ProviderMarker] != nil && cfg[platformlife.ProviderMarker] != "" {
		httpx.WriteError(w, httpx.BadRequest("config."+platformlife.ProviderMarker+" is set by a managed-services run only"))
		return
	}
	if raw := cfg["notOffered"]; raw != nil {
		es := externalservice.ExternalService{Config: cfg}
		names, ok := raw.([]any)
		if !ok || slices.ContainsFunc(names, func(name any) bool {
			return str(name) == "server-import" || str(name) == externalservice.OfferServerMedia || str(name) == externalservice.OfferLBHTTP || !es.CanSetOffer(str(name))
		}) {
			httpx.WriteError(w, httpx.BadRequest("config.notOffered must list services of this provider"))
			return
		}
	}
	doc, err := h.createExternalService(r.Context(), body)
	if httpx.WriteError(w, err) {
		return
	}
	// TODO(audit): write an admin audit event when a service is created.
	shapeExternalService(doc) // strips secret, _id→id
	httpx.OK(w, doc)
}

func providerRegionErr(cfg, stored pgdoc.M) *httpx.HTTPError {
	rawRegion, setsRegion := cfg["region"]
	rawRegions, setsRegions := cfg["regions"]
	if !setsRegion && !setsRegions {
		return nil // Allow unrelated edits to older providers with several regions.
	}
	if !setsRegion {
		rawRegion = stored["region"]
	}
	if !setsRegions {
		rawRegions = stored["regions"]
	}
	if err := externalservice.ValidateProviderRegion(rawRegion, rawRegions); err != nil {
		return httpx.BadRequest(err.Error())
	}
	return nil
}

// createExternalService validates and stores a new provider row from a POST /admin/service body and answers the
// stored document (secret encrypted, `_id` set). The handler and a platform run's stage 10 share it.
func (h *Handler) createExternalService(ctx context.Context, body map[string]any) (pgdoc.M, error) {
	name, _ := body["name"].(string)
	if name == "" {
		return nil, httpx.BadRequest("Name is required")
	}
	if herr := platformOnlySecretErr(body["secret"]); herr != nil {
		return nil, herr
	}
	doc := pgdoc.M{}
	for k, v := range body {
		if k == "id" || k == "_id" || k == "_class" || k == "prometheusAuth" {
			continue
		}
		if k != "config" && strings.EqualFold(k, "config") { // a typed read would merge it into config, past every check below
			return nil, httpx.BadRequest("Unknown field " + k + ": write config in lower case")
		}
		doc[k] = v
	}
	if _, ok := doc["type"]; !ok {
		doc["type"] = "CLOUD"
	}
	if _, ok := doc["status"]; !ok {
		doc["status"] = "PUBLIC"
	}
	answers := takeAnswers(doc)
	cfg, _ := doc["config"].(map[string]any)
	if functionEdge(cfg) != nil {
		return nil, errFunctionEdgeOwned
	}
	if herr := vaultProviderEditErr(cfg, nil); herr != nil {
		return nil, herr
	}
	delete(cfg, "platformAccessSource")
	if media, _ := cfg["media"].(map[string]any); media != nil {
		delete(media, "offered") // only the offer route can open customer media
	}
	delete(cfg, "lbHttpRouting") // not a setting of a new provider either (externalservice.OfferLBHTTP)
	if _, supplied := cfg["platformAccess"]; supplied {
		if err := h.esSvc.NormalizePlatformAccess(ctx, &externalservice.ExternalService{Config: cfg}); err != nil {
			return nil, httpx.BadRequest(err.Error())
		}
		audit.RecordSnapshots(ctx, pgdoc.M{}, pgdoc.M{"config.platformAccess": cfg["platformAccess"]})
	}
	if cfg["provider"] == "proxmox" {
		if err := externalservice.ValidatePVENetwork(cfg["network"], nil); err != nil {
			return nil, httpx.BadRequest(err.Error())
		}
		n, _ := cfg["network"].(map[string]any)
		delete(n, "peerBlockedCidrs")
		delete(n, "peering")
	}
	if d, _ := cfg["nvidiaDriver"].(map[string]any); d != nil {
		delete(d, "licence") // only the call that asks for it writes it (templatenvidia.go)
	}
	if herr := providerRegionErr(cfg, nil); herr != nil {
		return nil, herr
	}
	if herr := h.locationErr(ctx, cfg); herr != nil {
		return nil, herr
	}
	if herr := metricsBlockErr(cfg["metrics"]); herr != nil {
		return nil, herr
	}
	if herr := defaultQuotaErr(defaultQuotaOf(cfg), nil); herr != nil {
		return nil, herr
	}
	if cfg["provider"] == "truenas" {
		if _, err := externalservice.ParseSNATSources(cfg["snatSources"]); err != nil {
			return nil, httpx.BadRequest(err.Error())
		}
	}
	if cfg["provider"] == "powerdns" {
		if _, err := powerdns.OwnershipResolvers(cfg["ownershipResolvers"]); err != nil {
			return nil, httpx.BadRequest(err.Error())
		}
	}
	if herr := h.siteZoneErr(ctx, cfg, nil); herr != nil {
		return nil, herr
	}
	if herr := kamajiRemovedKeysErr(cfg); herr != nil {
		return nil, herr
	}
	if herr := kamajiClusterErr(cfg, nil); herr != nil {
		return nil, herr
	}
	if herr := h.kamajiLoadBalancerErr(ctx, cfg, nil); herr != nil {
		return nil, herr
	}
	if cfg["provider"] == "proxmox" {
		if err := externalservice.NvidiaDriverErr(cfg); err != nil {
			return nil, httpx.BadRequest(err.Error())
		}
		if err := externalservice.ValidatePVEGuestDNS(cfg["guestDns"]); err != nil {
			return nil, httpx.BadRequest(err.Error())
		}
	}
	if err := externalservice.ValidateAttachPolicy(cfg); err != nil {
		return nil, httpx.BadRequest(err.Error())
	}
	insert := func(ctx context.Context) error { return h.repo.InsertDocKeepID(ctx, externalServiceCollection, doc) }
	if row := insert; cfg["provider"] == externalservice.ProviderHostedDNS {
		insert = func(ctx context.Context) error {
			if err := h.repo.c(externalServiceCollection).Ensure(ctx); err != nil { // in the transaction a missing table is an error
				return err
			}
			return h.repo.db.WithTx(ctx, func(ctx context.Context) error {
				if err := h.holdSiteZone(ctx, "", cfg, nil); err != nil {
					return err
				}
				return row(ctx)
			})
		}
	}
	switch {
	case h.esSvc == nil:
	case cfg["provider"] == "kamaji":
		insert = h.newKubernetes(cfg, insert)
	case cfg["provider"] == "proxmox":
		var herr *httpx.HTTPError
		if insert, herr = h.newProxmox(ctx, doc, answers, insert); herr != nil { // before the secret is encrypted: it asks the cluster
			return nil, herr
		}
	}
	// Stable string _id (String-id convention — same shape as the seeded provider docs;
	// projects reference the service by this id string).
	doc["_id"] = pgdoc.NewID()
	doc["createdAt"] = time.Now().UTC()
	// Encrypt the whole (all-new, plaintext) secret sub-document before it reaches the datastore so cloud
	// credentials are never stored at rest — symmetric with the decrypt on the read path.
	if sec, ok := doc["secret"]; ok && h.esSvc != nil {
		doc["secret"] = h.esSvc.EncryptSecret(sec)
	}
	if herr := h.applyPrometheusAuth(doc, body["prometheusAuth"]); herr != nil {
		return nil, herr
	}
	if herr := h.checkObjectStoreRow(ctx, doc); herr != nil {
		return nil, herr
	}
	if herr := h.checkSandboxGoLive(ctx, doc); herr != nil {
		return nil, herr
	}
	if err := insert(ctx); err != nil {
		return nil, err
	}
	return doc, nil
}

// objectStoreTest proves an object-store connection before it is stored (POST /service/object-store/test): the
// installer calls it ahead of registering a row. A failed check is a 400 with the reason, like the Proxmox connection
// test. A blank provider means ceph-s3, which is what the installer's callers send.
func (h *Handler) objectStoreTest(w http.ResponseWriter, r *http.Request) {
	if !h.require(w, r, externalServiceManagePerm) {
		return
	}
	var body struct {
		Provider       string `json:"provider"`
		S3Endpoint     string `json:"s3Endpoint"`
		AdminAPIURL    string `json:"adminApiUrl"`
		Region         string `json:"region"`
		AdminAccessKey string `json:"adminAccessKey"`
		AdminSecretKey string `json:"adminSecretKey"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		httpx.WriteError(w, httpx.BadRequest("Invalid request body"))
		return
	}
	if herr := checkObjectStore(r.Context(), body.Provider, client.ObjectStoreConfig{
		S3Endpoint: body.S3Endpoint, AdminURL: body.AdminAPIURL, Region: body.Region,
		AdminAccessKey: body.AdminAccessKey, AdminSecretKey: body.AdminSecretKey,
	}); herr != nil {
		httpx.WriteError(w, herr)
		return
	}
	httpx.OK(w, map[string]any{"ok": true})
}

// objectStoreTestStored runs the same check on a stored row (POST /service/{id}/object-store/test), with its stored key,
// which the API never returns to the console.
func (h *Handler) objectStoreTestStored(w http.ResponseWriter, r *http.Request) {
	if !h.require(w, r, externalServiceManagePerm) {
		return
	}
	id := chi.URLParam(r, "id")
	doc, err := h.repo.FindDoc(r.Context(), externalServiceCollection, id)
	if httpx.WriteError(w, err) {
		return
	}
	if doc == nil {
		httpx.WriteError(w, serviceNotFoundErr(id))
		return
	}
	es := h.objectStoreOf(doc)
	if es == nil {
		httpx.WriteError(w, httpx.BadRequest("This provider is not an object store"))
		return
	}
	if herr := checkObjectStore(r.Context(), es.Provider(), es.CephConfig("", "", "", "")); herr != nil {
		httpx.WriteError(w, herr)
		return
	}
	httpx.OK(w, map[string]any{"ok": true})
}

// dnsTestStored asks a stored PowerDNS provider, its name servers and its resolvers (POST /service/{id}/test-dns) and changes nothing. An
// API that cannot be used is a 400 with the reason, like the other connection tests; the rest is a row for each check.
func (h *Handler) dnsTestStored(w http.ResponseWriter, r *http.Request) {
	if !h.require(w, r, externalServiceManagePerm) {
		return
	}
	id := chi.URLParam(r, "id")
	es, err := h.esSvc.Get(r.Context(), id)
	if errors.Is(err, externalservice.ErrNotFound) {
		err = serviceNotFoundErr(id)
	}
	if httpx.WriteError(w, err) {
		return
	}
	if !es.IsPowerDNS() {
		httpx.WriteError(w, httpx.BadRequest("This provider is not a PowerDNS server"))
		return
	}
	ds, err := es.PowerDNSService()
	if err != nil {
		httpx.WriteError(w, httpx.BadRequest("PowerDNS check failed: "+err.Error()))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	version, checks, err := ds.Test(ctx)
	if err != nil {
		httpx.WriteError(w, httpx.BadRequest("PowerDNS check failed: "+err.Error()).WithCause(err))
		return
	}
	if resolvers, err := powerdns.OwnershipResolvers(es.Config["ownershipResolvers"]); err != nil {
		checks = append(checks, powerdns.Check{ID: "resolvers", Status: "fail", Message: err.Error()})
	} else {
		checks = append(checks, powerdns.TestResolvers(ctx, resolvers)...)
	}
	httpx.OK(w, map[string]any{"version": version, "checks": checks})
}

// errObjectStoreCheck marks the HTTPError of a live object-store connection check, so PlatformRegister can tell a
// store that does not answer yet (the next look retries) from a refused row (a conflict).
var errObjectStoreCheck = errors.New("object store check")

func checkObjectStore(ctx context.Context, provider string, cfg client.ObjectStoreConfig) *httpx.HTTPError {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := client.CheckObjectStore(ctx, provider, cfg); err != nil {
		return httpx.BadRequest("Object store check failed: " + err.Error()).WithCause(fmt.Errorf("%w: %v", errObjectStoreCheck, err))
	}
	return nil
}

// objectStoreOf reads a doc as an object-store provider with its secret decrypted; nil for any other provider.
func (h *Handler) objectStoreOf(doc pgdoc.M) *externalservice.ExternalService {
	cfg, _ := doc["config"].(map[string]any)
	es := &externalservice.ExternalService{Config: cfg, Secret: doc["secret"]}
	if !es.IsObjectStore() {
		return nil
	}
	if h.esSvc != nil {
		h.esSvc.Decrypt(es)
	}
	return es
}

// checkObjectStoreRow proves an object-store row of any status: bootstrap provisions every one that is not disabled, and
// a DISABLED row can be turned on later.
func (h *Handler) checkObjectStoreRow(ctx context.Context, doc pgdoc.M) *httpx.HTTPError {
	es := h.objectStoreOf(doc)
	if es == nil {
		return nil
	}
	return checkObjectStore(ctx, es.Provider(), es.CephConfig("", "", "", ""))
}

// A write that leaves the connection alone (quota, features) still works while the store is down.
func providerConnection(doc pgdoc.M) string {
	cfg, _ := doc["config"].(map[string]any)
	return externalservice.ConnectionRevision(cfg, doc["secret"])
}

// externalServiceUpdate is the update path (PUT /service/{id} — the Connection-tab Save): persist
// the edited connection fields (name/status/defaultPricePlan/config/secret). Live validation only for an object store
// whose connection changed or that is turned on, and for a new address of a Proxmox provider beside another one.
func (h *Handler) externalServiceUpdate(w http.ResponseWriter, r *http.Request) {
	// TODO(audit): UPDATE PLATFORM audit event
	h.serviceFieldSet(w, r, h.applyServiceConnectionBody)
}

// applyServiceConnectionBody merges the editable ExternalService fields from the request body onto
// the stored doc: name/status/defaultPricePlan, config (overlay top-level keys so fields the form
// omits — e.g. features/templates — are preserved), and secret (merge only NON-blank values so a
// masked/empty password field never clobbers the stored credential).
func (h *Handler) applyServiceConnectionBody(req *http.Request, doc pgdoc.M) *httpx.HTTPError {
	var body map[string]any
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		return httpx.BadRequest("Invalid request body")
	}
	// Checked before anything is merged: a refused body leaves the stored doc as it was.
	if herr := platformOnlySecretErr(body["secret"]); herr != nil {
		return herr
	}
	c, _ := body["config"].(map[string]any)
	stored, _ := doc["config"].(map[string]any)
	// The draft may predate this request. writeProvider checks again under the row lock.
	if expected, sent := body["expectedSandboxTemplates"]; sent && !reflect.DeepEqual(expected, sandboxCatalog(stored)) {
		return errSandboxCatalogChanged
	}
	// The same for customers' own gateways: the block carries the setting as its editor read it, maybe long ago.
	if expected, sent := body["expectedCustomerGateway"]; sent && expected != customerGatewayOn(stored) {
		return errNetworkChanged
	}
	if herr := providerRegionErr(c, stored); herr != nil {
		return herr
	}
	if herr := h.locationErr(req.Context(), c); herr != nil {
		return herr
	}
	if herr := kindChangeErr(c, stored); herr != nil {
		return herr
	}
	if herr := defaultQuotaErr(defaultQuotaOf(c), defaultQuotaOf(stored)); herr != nil {
		return herr
	}
	delete(c, "platformAccessSource")
	if _, supplied := c["platformAccess"]; supplied && c["platformAccess"] == nil {
		return httpx.BadRequest("To clear Platform addresses, send an empty cidrs array")
	}
	delete(c, platformlife.ProviderMarker)   // the console sends it back as it read it; only a run sets it
	delete(c, platformlife.ProviderReplaced) // the same: the checks before the write go by who owns the row
	keepOmitted(c, stored)
	for _, k := range answerKeys { // for serviceFieldSet, which takes them out of the doc again
		if v, ok := body[k]; ok {
			doc[k] = v
		}
	}
	for _, k := range []string{"name", "status", "defaultPricePlan"} {
		if v, ok := body[k]; ok {
			doc[k] = v
		}
	}
	if c != nil {
		// Checked before the merge: a bad value must leave the stored doc as it was.
		if err := externalservice.ValidateAttachPolicy(c); err != nil {
			return httpx.BadRequest(err.Error())
		}
		if !reflect.DeepEqual(c["metrics"], stored["metrics"]) { // a form sends an older row's block back as it read it
			if herr := metricsBlockErr(c["metrics"]); herr != nil {
				return herr
			}
		}
		dropGatewayTokenID(c, body["secret"])
		cfg := ensureConfig(doc)
		if raw, ok := c["guestDns"]; ok && cfg["provider"] == "proxmox" {
			if err := externalservice.ValidatePVEGuestDNS(raw); err != nil {
				return httpx.BadRequest(err.Error())
			}
		}
		storedNetwork, storedCluster := cfg["network"], cfg["cluster"]
		was := maps.Clone(cfg)
		for k, v := range c {
			cfg[k] = v
		}
		if hasKey(c, "platformAccess") && !reflect.DeepEqual(was["platformAccess"], cfg["platformAccess"]) {
			if err := h.esSvc.NormalizePlatformAccess(req.Context(), &externalservice.ExternalService{ID: chi.URLParam(req, "id"), Config: cfg}); err != nil {
				return httpx.BadRequest(err.Error())
			}
		}
		if hasKey(c, "nvidiaDriver") && cfg["provider"] == "proxmox" {
			if err := externalservice.NvidiaDriverErr(cfg); err != nil {
				return httpx.BadRequest(err.Error())
			}
		}
		if _, ok := c["cluster"]; ok { // the body's cluster block replaced the stored one
			if herr := kamajiRemovedKeysErr(cfg); herr != nil {
				return herr
			}
			if herr := kamajiClusterErr(cfg, storedCluster); herr != nil {
				return herr
			}
			if herr := h.kamajiLoadBalancerErr(req.Context(), cfg, storedCluster); herr != nil {
				return herr
			}
		}
		// Only a body with a network block, and only for a problem the stored block does not have already.
		if raw, ok := c["network"]; ok && cfg["provider"] == "proxmox" {
			if err := externalservice.ValidatePVENetwork(raw, storedNetwork); err != nil {
				return httpx.BadRequest(err.Error())
			}
		}
		if raw, ok := c["storageProfiles"]; ok && cfg["provider"] == "proxmox" {
			if herr := h.validatePVEStorageProfiles(req, cfg, raw); herr != nil {
				return herr
			}
		}
		if id, ok := c["csiGatewayTokenId"]; ok && id == "" {
			delete(ensureMap(doc, "secret"), "csiGatewaySecret") // the token is taken away: its secret goes with it
		}
		if cfg["provider"] == "powerdns" {
			if _, err := powerdns.OwnershipResolvers(cfg["ownershipResolvers"]); err != nil {
				return httpx.BadRequest(err.Error())
			}
		}
		if herr := h.siteZoneErr(req.Context(), cfg, was); herr != nil {
			return herr
		}
		if cfg["provider"] == "truenas" {
			if _, err := externalservice.ParseSNATSources(c["snatSources"]); err != nil {
				return httpx.BadRequest(err.Error())
			}
		}
	}
	if s, ok := body["secret"].(map[string]any); ok {
		secret := ensureMap(doc, "secret")
		for k, v := range s {
			if str, isStr := v.(string); isStr && str == "" {
				continue // skip blank (masked password field) — keep the stored value
			}
			// Encrypt each NEWLY-supplied value before it lands in the datastore. Only new values are
			// encrypted — the stored (already-ciphertext) values are left untouched above, so a
			// re-save never double-encrypts them. Symmetric with the decrypt on read.
			if h.esSvc != nil {
				secret[k] = h.esSvc.EncryptSecret(v)
			} else {
				secret[k] = v
			}
		}
	}
	return h.applyPrometheusAuth(doc, body["prometheusAuth"])
}

// externalServiceDelete refuses reverse DNS references first. A live peering normally also has projects and resources:
// it reports the drain required next, then the usual in-use errors in their original order. No cloud teardown here.
func (h *Handler) externalServiceDelete(w http.ResponseWriter, r *http.Request) {
	if !h.require(w, r, externalServiceManagePerm) {
		return
	}
	id := chi.URLParam(r, "id")
	var inUse error
	for _, check := range []struct{ collection, what string }{{"project", "projects"}, {"users", "users"}, {"cloudResource", "cloud resources"}} {
		held, err := h.repo.externalServiceInUse(r.Context(), check.collection, id)
		if httpx.WriteError(w, err) {
			return
		}
		if held {
			inUse = httpx.BadRequest("External service is in use for some " + check.what)
			break
		}
	}
	err := h.compared(r.Context(), func(ctx context.Context) error {
		seen, err := h.repo.FindDoc(ctx, externalServiceCollection, id)
		if err != nil {
			return err
		}
		seenConfig, _ := seen["config"].(map[string]any)
		if kind := seenConfig["provider"]; h.reverseDNS != nil {
			if kind == "powerdns" || kind == "proxmox" { // the kinds that reverse zones name
				if err := h.lockReverseZones(ctx); err != nil {
					return err
				}
			}
			if err := h.reverseProviderFree(ctx, id); err != nil {
				return err
			}
		}
		// Locked as a save locks it (writeProvider): one that runs now is read with what it stored.
		var existing pgdoc.M
		if _, err := h.repo.c(externalServiceCollection).GetForUpdate(ctx, id, &existing); err != nil {
			return err
		}
		stored, _ := existing["config"].(map[string]any)
		// The kind was read without a lock and decided whether the zones are locked. A save may have made it a PowerDNS provider since.
		if existing != nil && str(stored["provider"]) != str(seenConfig["provider"]) {
			return httpx.NewError(http.StatusConflict, http.StatusConflict, "The provider was changed at the same time. Try again")
		}
		if err := h.checkPeeringProvider(ctx, id, &externalservice.ExternalService{Config: stored}, nil); err != nil {
			return err
		}
		if inUse != nil {
			return inUse
		}
		if err := h.checkMetalProvider(ctx, id); err != nil {
			return err
		}
		// In use if another provider belongs to this Proxmox cluster: its link would name nothing. A disabled one counts too.
		if h.esSvc != nil {
			names, err := h.esSvc.NamedBy(ctx, id)
			if err != nil {
				return err
			}
			if len(names) > 0 {
				return httpx.BadRequest("External service is in use for some providers: " + strings.Join(names, ", ") +
					". Delete them first, or save another id, or an empty one, as their proxmoxServiceId")
			}
		}
		if existing == nil {
			return serviceNotFoundErr(id)
		}
		// In use while a released address waits for its old reverse name: the next provider with the same pool would not know of it.
		if held, err := project.NewPublicIPRepo(h.repo.db).HasHolds(ctx, id); err != nil {
			return err
		} else if held {
			return httpx.BadRequest("External service still has released addresses that are held until their old reverse names are gone from the DNS. Try again later")
		}
		// In use if an ISO row is left, also a catalog import that no project owns: only this provider can settle and remove its copy.
		if h.mediaCatalog != nil {
			if held, err := h.mediaCatalog.ProviderHeld(ctx, id); err != nil {
				return err
			} else if held {
				return httpx.BadRequest("External service is in use for some ISO files. Settle unfinished copies and remove the files, the official ISO catalog included, first")
			}
		}
		if herr := vaultProviderEditErr(nil, stored); herr != nil && stored[externalservice.DataGoneKey] == nil {
			return herr
		}
		if err := h.holdSiteZone(ctx, id, map[string]any{"provider": stored["provider"]}, stored); err != nil {
			return err
		}
		if err := h.FunctionEdgeFree(ctx, id); err != nil {
			return err
		}
		if h.reverseDNS != nil && stored["provider"] == "proxmox" {
			if _, err := h.reverseDNS.Networks.DeleteMany(ctx, pgdoc.M{"serviceId": id}); err != nil {
				return err
			}
		}
		_, err = h.repo.DeleteDoc(ctx, externalServiceCollection, id)
		return err
	})
	if httpx.WriteError(w, err) {
		return
	}
	// TODO(audit): DELETE PLATFORM audit event
	// a 200 with no body.
	w.WriteHeader(http.StatusOK)
}

// externalServiceUpdateNoProvision handles PUT /{id}/update: look up by id (404 if absent) →
// persist the edited connection fields (same merge as the Connection-tab Save) → save. No cloud
// call (this is the no-provision update path).
func (h *Handler) externalServiceUpdateNoProvision(w http.ResponseWriter, r *http.Request) {
	h.serviceFieldSet(w, r, h.applyServiceConnectionBody)
}

// defaultQuotaErr refuses a default quota with a limit that is not a whole number. A form sends an older row's quota back
// as it read it: what is stored passes.
func defaultQuotaErr(quota, stored any) *httpx.HTTPError {
	limits, _ := quota.(map[string]any)
	if key := externalservice.DefaultQuotaNotWhole(limits); key != "" && !reflect.DeepEqual(quota, stored) {
		return httpx.BadRequest("quota." + key + " must be a whole number")
	}
	return nil
}

func defaultQuotaOf(cfg map[string]any) any {
	provisioning, _ := cfg["provisioning"].(map[string]any)
	return provisioning["quota"]
}

// externalServiceUpdateQuota handles PUT /{id}/quota: config.provisioning.quota = body (the whole
// quota object is stored; nothing is pushed to the provider from here).
func (h *Handler) externalServiceUpdateQuota(w http.ResponseWriter, r *http.Request) {
	h.serviceFieldSet(w, r, func(req *http.Request, doc pgdoc.M) *httpx.HTTPError {
		var body json.RawMessage
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			return httpx.BadRequest("Invalid request body")
		}
		var limits map[string]any
		_ = json.Unmarshal(body, &limits) // not an object: stored as before, no limit is read from it
		if herr := defaultQuotaErr(limits, nil); herr != nil {
			return herr
		}
		cfg := ensureConfig(doc)
		prov := ensureMap(cfg, "provisioning")
		prov["quota"] = rawJSON(body)
		return nil
	})
}

// externalServiceUpdateFeatures handles PUT /{id}/features:
// config.features = body (+ config.enabledConsoleTypes = features.enabledConsoleTypes when present).
func (h *Handler) externalServiceUpdateFeatures(w http.ResponseWriter, r *http.Request) {
	h.serviceFieldSet(w, r, func(req *http.Request, doc pgdoc.M) *httpx.HTTPError {
		var body map[string]any
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			return httpx.BadRequest("Invalid request body")
		}
		cfg := ensureConfig(doc)
		cfg["features"] = body
		// Copy enabledConsoleTypes onto config when the body carries it.
		if v, ok := body["enabledConsoleTypes"]; ok && v != nil {
			cfg["enabledConsoleTypes"] = v
		}
		return nil
	})
}

// externalServiceUpdateConfiguration handles PUT /{id}/configuration:
// name = body.name, status = body.status (the rest of the stored doc is preserved).
func (h *Handler) externalServiceUpdateConfiguration(w http.ResponseWriter, r *http.Request) {
	h.serviceFieldSet(w, r, func(req *http.Request, doc pgdoc.M) *httpx.HTTPError {
		var body map[string]any
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			return httpx.BadRequest("Invalid request body")
		}
		doc["name"] = body["name"]
		doc["status"] = body["status"]
		return nil
	})
}

// externalServiceOffer changes one product on the locked row. Closing an offer
// never needs a live provider, even when the site is closing for maintenance.
func (h *Handler) externalServiceOffer(w http.ResponseWriter, r *http.Request) {
	if !h.require(w, r, externalServiceManagePerm) {
		return
	}
	var body struct {
		Service         string `json:"service"`
		Offered         *bool  `json:"offered"`
		AcceptedLicence bool   `json:"acceptedLicence"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10))
	dec.DisallowUnknownFields()
	if dec.Decode(&body) != nil || dec.Decode(new(any)) != io.EOF || body.Service == "" || body.Offered == nil {
		httpx.WriteError(w, httpx.BadRequest("Provide a service name and offered: true or false"))
		return
	}
	id := chi.URLParam(r, "id")
	var doc pgdoc.M
	err := h.repo.db.WithTx(r.Context(), func(ctx context.Context) error {
		store := h.repo.c(externalServiceCollection)
		found, err := store.GetForUpdate(ctx, id, &doc)
		if err != nil {
			return err
		}
		if !found {
			return serviceNotFoundErr(id)
		}
		es := externalservice.ExternalService{Config: ensureConfig(doc)}
		if !es.CanSetOffer(body.Service) {
			return httpx.BadRequest("Choose a service of this provider")
		}
		if body.Service == externalservice.OfferServerMedia && *body.Offered {
			if !body.AcceptedLicence {
				return httpx.BadRequest("Confirm the hosting licence terms before enabling customer ISOs")
			}
			live, err := h.esSvc.Get(ctx, id)
			if err != nil {
				return err
			}
			cc, err := pve.New(live.PVEConfig())
			if err != nil {
				return httpx.BadRequest("Could not create a Proxmox client for the customer ISO Check")
			}
			for _, c := range pveMediaChecks(ctx, cc, live, true) {
				if c.Status == checkFail {
					return httpx.NewError(http.StatusConflict, http.StatusConflict, c.Message)
				}
			}
		}
		if es.Offered(body.Service) == *body.Offered {
			audit.NoEvent(ctx)
			return nil
		}
		field := "offered." + body.Service
		audit.RecordSnapshots(ctx, pgdoc.M{field: !*body.Offered}, pgdoc.M{field: *body.Offered})
		if body.Service == "server-import" {
			cfg := ensureMap(es.Config, "migration")
			cfg["customerFiles"] = *body.Offered
			_, err = store.SetByID(ctx, id, pgdoc.M{"config.migration": cfg}, nil)
			return err
		}
		if body.Service == externalservice.OfferServerMedia {
			cfg := ensureMap(es.Config, "media")
			cfg["offered"] = *body.Offered
			_, err = store.SetByID(ctx, id, pgdoc.M{"config.media": cfg}, nil)
			return err
		}
		if body.Service == externalservice.OfferLBHTTP {
			es.Config["lbHttpRouting"] = *body.Offered
			_, err = store.SetByID(ctx, id, pgdoc.M{"config.lbHttpRouting": *body.Offered}, nil)
			return err
		}
		names := es.NotOffered()
		if *body.Offered {
			names = slices.DeleteFunc(names, func(name string) bool { return name == body.Service })
		} else {
			names = append(names, body.Service)
		}
		es.Config["notOffered"] = names
		_, err = store.SetByID(ctx, id, pgdoc.M{"config.notOffered": names}, nil)
		return err
	})
	if !httpx.WriteError(w, err) {
		shapeExternalService(doc)
		httpx.OK(w, doc)
	}
}

// externalServiceUpdateAttachPolicy handles PUT /{id}/attach-policy: {"attachToNewProjects": true|false} sets
// config.attachToNewProjects and nothing else, as a single-key write in the database (no read-modify-replace of the
// doc: a connection save landing at the same time is neither reverted nor reverts this). It is not a connection or
// status change, so the object-store and sandbox go-live checks do not apply. A missing or non-boolean value is a 400
// and stores nothing.
func (h *Handler) externalServiceUpdateAttachPolicy(w http.ResponseWriter, r *http.Request) {
	if !h.require(w, r, externalServiceManagePerm) {
		return
	}
	v, herr := decodeAttachPolicy(r)
	if herr != nil {
		httpx.WriteError(w, herr)
		return
	}
	id := chi.URLParam(r, "id")
	ok, err := h.repo.SetAttachPolicy(r.Context(), id, v)
	if httpx.WriteError(w, err) {
		return
	}
	if !ok {
		httpx.WriteError(w, serviceNotFoundErr(id))
		return
	}
	doc, err := h.repo.FindDoc(r.Context(), externalServiceCollection, id)
	if httpx.WriteError(w, err) {
		return
	}
	if doc == nil {
		httpx.WriteError(w, serviceNotFoundErr(id))
		return
	}
	shapeExternalService(doc)
	httpx.OK(w, doc)
}

// decodeAttachPolicy reads {"attachToNewProjects": bool} and nothing else.
func decodeAttachPolicy(req *http.Request) (bool, *httpx.HTTPError) {
	var body map[string]any
	if err := json.NewDecoder(io.LimitReader(req.Body, 4<<10)).Decode(&body); err != nil {
		return false, httpx.BadRequest("Invalid request body")
	}
	for k := range body {
		if k != externalservice.AttachPolicyKey {
			return false, httpx.BadRequest("Only " + externalservice.AttachPolicyKey + " can be set here")
		}
	}
	v, ok := body[externalservice.AttachPolicyKey].(bool)
	if !ok {
		return false, httpx.BadRequest(externalservice.AttachPolicyKey + " must be true or false")
	}
	return v, nil
}

// SetAttachPolicy writes config.attachToNewProjects alone (jsonb_set on the stored doc; a doc without a config object
// gets one). False when there is no such provider.
func (r *Repo) SetAttachPolicy(ctx context.Context, id string, on bool) (bool, error) {
	tag, err := r.db.Pool.Exec(ctx, `UPDATE "externalService" SET doc=jsonb_set(
	   CASE WHEN jsonb_typeof(doc->'config')='object' THEN doc ELSE jsonb_set(doc,'{config}','{}'::jsonb,true) END,
	   '{config,`+externalservice.AttachPolicyKey+`}',to_jsonb($2::boolean),true) WHERE id=$1`, id, on)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "42P01" {
			return false, nil
		}
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}

// externalServiceUpdateNvidiaDriver handles PUT /{id}/nvidia-driver of a Proxmox provider: {"geforce": true|false} sets
// config.nvidiaDriver.geforce, the operator's answer to NVIDIA's licence for GeForce cards, and nothing else. The row is locked
// while it is read and written, so a save of the GPU mappings at the same time is not reverted; that save keeps the answer
// (keepNvidiaDriver). As attach-policy it needs no live check.
func (h *Handler) externalServiceUpdateNvidiaDriver(w http.ResponseWriter, r *http.Request) {
	if !h.require(w, r, externalServiceManagePerm) {
		return
	}
	var req struct {
		GeForce *bool `json:"geforce"`
	}
	if !decodeStrictBody(w, r, &req) {
		return
	}
	if req.GeForce == nil {
		httpx.WriteError(w, httpx.BadRequest("geforce must be true or false"))
		return
	}
	id := chi.URLParam(r, "id")
	var doc pgdoc.M
	err := h.repo.db.WithTx(r.Context(), func(ctx context.Context) error {
		found, err := h.repo.c(externalServiceCollection).GetForUpdate(ctx, id, &doc)
		if err != nil {
			return err
		}
		if !found {
			return serviceNotFoundErr(id)
		}
		cfg := ensureConfig(doc)
		if cfg["provider"] != "proxmox" {
			return httpx.BadRequest("Only a Proxmox provider has images with the NVIDIA driver")
		}
		was := geforceOn(cfg)
		if was == *req.GeForce {
			audit.NoEvent(ctx)
			return nil
		}
		driver := ensureMap(cfg, "nvidiaDriver")
		driver["geforce"] = *req.GeForce
		audit.RecordSnapshots(ctx, map[string]any{"geforce": was}, map[string]any{"geforce": *req.GeForce})
		_, err = h.repo.c(externalServiceCollection).SetByID(ctx, id, pgdoc.M{"config.nvidiaDriver": driver}, nil)
		return err
	})
	if httpx.WriteError(w, err) {
		return
	}
	shapeExternalService(doc)
	httpx.OK(w, doc)
}

// geforceOn is config.nvidiaDriver.geforce: off unless it is true.
func geforceOn(cfg map[string]any) bool {
	return (&externalservice.ExternalService{Config: cfg}).PVENvidiaGeForce()
}

// externalServiceGPUNodeGroups handles PUT /{id}/gpu-node-groups of a Kubernetes provider. The caller has looked at the Cluster API
// provider for Proxmox that runs on its services cluster and says that it gives nodes their GPUs: installer stage 60, or the
// operator of a site made by hand. It writes config.cluster.gpuNodeGroups: true where the key is absent, and nothing else, with the
// row locked: a false is the operator's word, and nothing that is saved at the same time is taken back. With proxmoxServiceId the
// provider has to belong to that Proxmox provider, whose site the caller looked at. The row of an installation is its runs' to write.
func (h *Handler) externalServiceGPUNodeGroups(w http.ResponseWriter, r *http.Request) {
	if !h.require(w, r, externalServiceManagePerm) {
		return
	}
	var req struct {
		ProxmoxServiceID string `json:"proxmoxServiceId"`
	}
	if !decodeStrictBody(w, r, &req) {
		return
	}
	id := chi.URLParam(r, "id")
	var value any
	err := h.repo.db.WithTx(r.Context(), func(ctx context.Context) error {
		var doc pgdoc.M
		found, err := h.repo.c(externalServiceCollection).GetForUpdate(ctx, id, &doc)
		if err != nil {
			return err
		}
		if !found {
			return serviceNotFoundErr(id)
		}
		cfg := ensureConfig(doc)
		cluster, set := cfg["cluster"].(map[string]any)
		switch {
		case cfg["provider"] != "kamaji" || !set:
			return httpx.BadRequest("Only a Kubernetes provider with a cluster block has config.cluster.gpuNodeGroups")
		case runsWrite(cfg):
			return httpx.NewError(http.StatusConflict, http.StatusConflict, "This provider belongs to a managed-services installation, whose runs write config.cluster.gpuNodeGroups")
		case req.ProxmoxServiceID != "" && req.ProxmoxServiceID != kamajiCompute(cfg):
			return httpx.NewError(http.StatusConflict, http.StatusConflict, "This provider has its nodes on another Proxmox provider (config.cluster.proxmoxServiceId)")
		}
		if value = cluster["gpuNodeGroups"]; value != nil {
			audit.NoEvent(ctx)
			return nil
		}
		value = true
		audit.RecordSnapshots(ctx, map[string]any{"config.cluster.gpuNodeGroups": nil}, map[string]any{"config.cluster.gpuNodeGroups": true})
		_, err = h.repo.c(externalServiceCollection).SetByID(ctx, id, pgdoc.M{"config.cluster.gpuNodeGroups": true}, nil)
		return err
	})
	if httpx.WriteError(w, err) {
		return
	}
	httpx.OK(w, map[string]any{"id": id, "gpuNodeGroups": value})
}

// externalServiceUpdateMetricsConfig handles PUT /{id}/metrics-config:
// config.metrics = {source, prometheus:{…}} plus, when supplied, the encrypted credential
// leaves secret.prometheusBasicPassword / secret.prometheusBearerToken (blank = leave the
// stored value unchanged, the connection-save convention; "-" = clear). The response strips
// `secret` via shapeExternalService like every other field-set PUT.
func (h *Handler) externalServiceUpdateMetricsConfig(w http.ResponseWriter, r *http.Request) {
	h.serviceFieldSet(w, r, h.applyMetricsConfig)
}

type prometheusAuth struct {
	BasicPassword string `json:"basicPassword"`
	BearerToken   string `json:"bearerToken"`
}

// Provider creates and connection saves take a free-form body. Decode only the
// write-only block and apply it after the other secret values are encrypted.
func (h *Handler) applyPrometheusAuth(doc pgdoc.M, raw any) *httpx.HTTPError {
	if raw == nil {
		return nil
	}
	var auth prometheusAuth
	fields, ok := raw.(map[string]any)
	if !ok || decodeTyped(fields, &auth) != nil {
		return httpx.BadRequest("Invalid prometheusAuth")
	}
	auth.store(h, doc)
	return nil
}

func (auth *prometheusAuth) store(h *Handler, doc pgdoc.M) {
	if auth == nil {
		return
	}
	secret := ensureMap(doc, "secret")
	setSecretLeaf(h, secret, "prometheusBasicPassword", auth.BasicPassword)
	setSecretLeaf(h, secret, "prometheusBearerToken", auth.BearerToken)
}

// applyMetricsConfig is the metrics-config apply closure, named so the validation matrix is
// unit-testable without the repo. Semantics: config.metrics is MERGED, not replaced — a
// source-only toggle (the natural payload for switching to none and back) must not
// discard the stored prometheus connection config. When the effective source is prometheus,
// a usable URL must exist (supplied now or already stored) — otherwise the failure would
// surface as hourly per-server job errors with traffic silently unbilled, exactly what the
// /metrics-test probe exists to prevent.
func (h *Handler) applyMetricsConfig(req *http.Request, doc pgdoc.M) *httpx.HTTPError {
	var body struct {
		Source     string `json:"source"`
		Prometheus *struct {
			URL            string            `json:"url"`
			Schema         string            `json:"schema"`
			Headers        map[string]string `json:"headers"`
			BasicUser      string            `json:"basicUser"`
			InsecureTLS    bool              `json:"insecureTls"`
			CACert         string            `json:"caCert"`
			TimeoutSeconds int               `json:"timeoutSeconds"`
		} `json:"prometheus"`
		PrometheusAuth *prometheusAuth `json:"prometheusAuth"`
	}
	if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
		return httpx.BadRequest("Invalid request body")
	}
	switch body.Source {
	case externalservice.MetricsSourcePrometheus, externalservice.MetricsSourceNone, externalservice.MetricsSourcePVE:
	default:
		return httpx.BadRequest("source must be one of: pve, prometheus, none")
	}
	cfg := ensureConfig(doc)
	metricsCfg := ensureMap(cfg, "metrics")
	metricsCfg["source"] = body.Source
	if body.Prometheus != nil {
		p := body.Prometheus
		if herr := prometheusPlaintextErr(p.URL, slices.Collect(maps.Keys(p.Headers))); herr != nil {
			return herr
		}
		switch p.Schema {
		case "", metrics.PromSchemaLibvirtExporter:
		default:
			return httpx.BadRequest("prometheus.schema must be one of: libvirt-exporter")
		}
		if p.TimeoutSeconds < 0 {
			return httpx.BadRequest("prometheus.timeoutSeconds must be zero (default) or positive")
		}
		headers := pgdoc.M{}
		for k, v := range p.Headers {
			if k != "" && v != "" {
				headers[k] = v
			}
		}
		metricsCfg["prometheus"] = pgdoc.M{
			"url": p.URL, "schema": p.Schema, "headers": headers,
			"basicUser": p.BasicUser, "insecureTls": p.InsecureTLS,
			"caCert": p.CACert, "timeoutSeconds": p.TimeoutSeconds,
		}
	}
	if body.Source == externalservice.MetricsSourcePrometheus && storedPromURL(metricsCfg) == "" {
		return httpx.BadRequest("prometheus.url is required when source is prometheus (none stored)")
	}
	body.PrometheusAuth.store(h, doc)
	return nil
}

// credentialHeader matches the header names that carry a credential. X-Scope-OrgID, the usual one, names a tenant.
var credentialHeader = regexp.MustCompile(`(?i)cookie|auth|token|key|secret|password`)

// prometheusPlaintextErr refuses a Prometheus address or header with a credential in it, and an address that is none.
// Credentials go through prometheusAuth (encrypted at rest, stripped from admin reads): config.* is returned to
// read-only admins.
func prometheusPlaintextErr(address string, headers []string) *httpx.HTTPError {
	if address != "" {
		u, err := url.Parse(address)
		if err != nil || !strings.HasPrefix(address, "http://") && !strings.HasPrefix(address, "https://") {
			return httpx.BadRequest("prometheus.url must be an http(s) URL")
		}
		if u.User != nil {
			return httpx.BadRequest("prometheus.url must not embed credentials — use prometheusAuth")
		}
	}
	for _, name := range headers {
		if credentialHeader.MatchString(name) {
			return httpx.BadRequest(fmt.Sprintf("prometheus.headers must not carry credentials (%s) — use prometheusAuth", name))
		}
	}
	return nil
}

// metricsBlockErr is the same check on a whole config.metrics block, as the provider create and the connection save take it.
func metricsBlockErr(raw any) *httpx.HTTPError {
	m, _ := raw.(map[string]any)
	p, _ := m["prometheus"].(map[string]any)
	headers, _ := p["headers"].(map[string]any)
	return prometheusPlaintextErr(str(p["url"]), slices.Collect(maps.Keys(headers)))
}

// sentCredential is the addresses of one service in a provider's config and the stored secrets that the portal sends there
// as they are. names are the secrets' fields, for the refusal.
type sentCredential struct {
	origins []string
	names   string
	secrets []string
}

func sentCredentials(doc pgdoc.M) []sentCredential {
	cfg, _ := doc["config"].(map[string]any)
	secret, _ := doc["secret"].(map[string]any)
	m, _ := cfg["metrics"].(map[string]any)
	sb, _ := cfg["sandbox"].(map[string]any)
	registry, _, _ := strings.Cut(str(sb["templateRegistry"]), "/")
	return []sentCredential{
		{origins(storedPromURL(m)), "prometheusAuth", []string{str(secret["prometheusBearerToken"]), str(secret["prometheusBasicPassword"])}},
		{origins(str(cfg["apiUrl"])), "secret.apiKey", []string{str(secret["apiKey"])}}, // PowerDNS and TrueNAS
		{origins(registry), "secret.registryGcPassword, secret.registryMirror", []string{str(secret["registryGcPassword"]), str(secret["registryMirror"])}},
		{origins((&externalservice.ExternalService{Config: cfg}).PVEConfig().Endpoints()...), pveSecretNames,
			[]string{str(secret["tokenSecret"]), str(secret["seedInventoryTokenSecret"]), str(secret["mediaCAPITokenSecret"]), str(secret["csiGatewaySecret"])}},
	}
}

// pveSecretNames are the token secrets of a Proxmox provider: each goes to every address of it. Nobody can enter the CSI
// gateway's again when the portal made it: it is cleared with the move and made anew (csigw.Tokens.Ensure).
const pveSecretNames = "secret.tokenSecret, and secret.seedInventoryTokenSecret and secret.mediaCAPITokenSecret if the provider has them; " +
	"for the block volumes token send an empty config.csiGatewayTokenId and turn block volumes on again after the save"

// origins are the urlOrigin of every address that is set.
func origins(addresses ...string) []string {
	var out []string
	for _, a := range addresses {
		if o := urlOrigin(a); o != "" {
			out = append(out, o)
		}
	}
	return out
}

// movedCredentialErr refuses a save that would send a stored credential to another server: whoever may edit the provider
// may not read the credential, and could read it there. An address that was cleared before counts as another one.
// ponytail: a secret counts as entered again when its stored form differs, which it always does while an encryption key
// is set. Without one, the same credential for the new address has to follow in a second save.
func movedCredentialErr(was, now []sentCredential) *httpx.HTTPError {
	for i, c := range now {
		if !slices.ContainsFunc(c.origins, func(o string) bool { return !slices.Contains(was[i].origins, o) }) {
			continue
		}
		for j, s := range c.secrets {
			if s != "" && s == was[i].secrets[j] {
				return httpx.BadRequest("Enter the credential again for the new address: the stored one is sent only to the server it was entered for (" + c.names + ")")
			}
		}
	}
	return nil
}

// urlOrigin is the scheme, host and port of an address; the address itself when it has no host.
func urlOrigin(address string) string {
	u, err := url.Parse(address)
	if err != nil || u.Host == "" {
		return address
	}
	port := u.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[u.Scheme]
	}
	return u.Scheme + "://" + strings.ToLower(u.Hostname()) + ":" + port
}

// storedPromURL reads metrics.prometheus.url out of the (merged) metrics config map
// (pgdoc.M is a map[string]any alias, so this covers fresh writes and stored docs alike).
func storedPromURL(metricsCfg pgdoc.M) string {
	if p, ok := metricsCfg["prometheus"].(map[string]any); ok {
		s, _ := p["url"].(string)
		return s
	}
	return ""
}

// platformOnlySecretErr refuses a provider secret that carries secret.functionWakeToken, at a create or an update of
// the provider API (operator input, and stage 10's body, which never has it). Only a platform run stores that token
// (PlatformFunctionWakeToken): it mints it once and replaces it on an apply started with rotateFunctionWakeToken.
// A token written by hand would let a proxy that holds it report and so open the functions gate on a sandbox chart
// that has no function objects. Any value is refused, blank too: there is nothing an operator may do with this key.
// The same holds for secret.functionPublicWakeToken, the public proxy's bearer, which only a platform run mints.
func platformOnlySecretErr(secret any) *httpx.HTTPError {
	if s, _ := secret.(map[string]any); s != nil {
		if _, ok := s["functionWakeToken"]; ok {
			return httpx.BadRequest("secret.functionWakeToken is stored only by a platform run, which mints it once; to replace it, start an apply with rotateFunctionWakeToken")
		}
		if _, ok := s["functionPublicWakeToken"]; ok {
			return httpx.BadRequest("secret.functionPublicWakeToken is stored only by a platform run, which mints it")
		}
	}
	return nil
}

// dropGatewayTokenID takes config.csiGatewayTokenId out of a body that does not carry its secret. The provider form
// sends back the id it read, so a page opened before a rotation of the token would put the old id beside the new
// secret. The two are one value: set together, or cleared with an empty id.
func dropGatewayTokenID(cfg map[string]any, secret any) {
	s, _ := secret.(map[string]any)
	if v, _ := s["csiGatewaySecret"].(string); v == "" && cfg["csiGatewayTokenId"] != "" {
		delete(cfg, "csiGatewayTokenId")
	}
}

// gatewayToken is the CSI gateway's token pair on a provider document, the secret as it is stored.
func gatewayToken(doc pgdoc.M) (pair [2]string) {
	cfg, _ := doc["config"].(map[string]any)
	secret, _ := doc["secret"].(map[string]any)
	pair[0], _ = cfg["csiGatewayTokenId"].(string)
	pair[1], _ = secret["csiGatewaySecret"].(string)
	return pair
}

// setSecretLeaf applies the blank-keeps / "-"-clears convention to one encrypted secret
// leaf: a non-blank value is encrypted and stored, blank leaves the stored value untouched,
// and the literal "-" removes it (so an operator can revoke a credential without pasting a
// replacement).
func setSecretLeaf(h *Handler, secret pgdoc.M, key, value string) {
	switch value {
	case "":
	case "-":
		delete(secret, key)
	default:
		if h.esSvc != nil {
			secret[key] = h.esSvc.EncryptSecret(value)
		} else {
			secret[key] = value
		}
	}
}

// serviceFieldSet is the shared body for every persisted field-set PUT (and the no-op /update):
// gate ADMIN_SERVICE_MANAGE → look up by id (404, exact "Service not found: %s") → apply the
// per-field mutation onto the stored doc → ReplaceDoc → return the shaped doc (shapeExternalService)
// with the secret stripped. The `apply` closure decodes the body and mutates the doc; a returned
// *HTTPError (e.g. a bad body) short-circuits before the find. This is a look-up → mutate → save.
func (h *Handler) serviceFieldSet(w http.ResponseWriter, r *http.Request, apply func(*http.Request, pgdoc.M) *httpx.HTTPError) {
	if !h.require(w, r, externalServiceManagePerm) {
		return
	}
	id := chi.URLParam(r, "id")
	doc, err := h.repo.FindDoc(r.Context(), externalServiceCollection, id)
	if httpx.WriteError(w, err) {
		return
	}
	if doc == nil {
		httpx.WriteError(w, serviceNotFoundErr(id))
		return
	}
	status := doc["status"]
	was := readOf(doc)
	wasSent := sentCredentials(doc)
	delete(doc, "prometheusAuth") // older creates kept the request block, in plain text
	aerr := apply(r, doc)
	if aerr == nil {
		aerr = movedCredentialErr(wasSent, sentCredentials(doc))
	}
	if aerr != nil {
		httpx.WriteError(w, aerr)
		return
	}
	answers := takeAnswers(doc)
	// Turning a service off must work with the store down; turning one on proves it, as its connection may predate the check.
	newConnection := providerConnection(doc) != was.connection
	if newConnection || (doc["status"] != status && doc["status"] != externalservice.StatusDisabled) {
		if herr := h.checkObjectStoreRow(r.Context(), doc); herr != nil {
			httpx.WriteError(w, herr)
			return
		}
	}
	if newConnection {
		delete(doc, "provisionError") // it was about the old connection
	}
	// A sandbox provider stays or goes live only while its release gates hold.
	if herr := h.checkSandboxGoLive(r.Context(), doc); herr != nil {
		httpx.WriteError(w, herr)
		return
	}
	if herr := h.checkPublicEdge(r.Context(), doc, was.functions); herr != nil {
		httpx.WriteError(w, herr)
		return
	}
	save := func(ctx context.Context) error {
		return h.writeProvider(ctx, id, doc, was, func(ctx context.Context) error {
			return h.repo.ReplaceDoc(ctx, externalServiceCollection, id, doc)
		})
	}
	if es := (&externalservice.ExternalService{Config: ensureConfig(doc)}); es.IsProxmox() && h.esSvc != nil {
		var herr *httpx.HTTPError
		if save, herr = h.changedProxmox(r.Context(), id, doc, answers, was, save); herr != nil {
			httpx.WriteError(w, herr)
			return
		}
	}
	// A driver image that this save pins is not deleted as an old one at the same time (templateupdates.NvidiaImagesLock).
	if !reflect.DeepEqual(was.templates, ensureConfig(doc)["templates"]) {
		release, ok, err := h.repo.db.TryAdvisoryLock(r.Context(), templateupdates.NvidiaImagesLock(id))
		if err == nil && !ok {
			err = httpx.NewError(http.StatusConflict, http.StatusConflict, "An image with the NVIDIA driver is being published or deleted on this provider at the moment, and this save changes config.templates. Try again in a minute")
		}
		if httpx.WriteError(w, err) {
			return
		}
		defer release()
	}
	if httpx.WriteError(w, save(r.Context())) {
		return
	}
	// A lower floor lets the reaper stop functions the old one held: their stops are dated from now, not before.
	if next, ok := functionsBlock(doc); ok && h.lowerFunctionFloors != nil {
		if err := h.lowerFunctionFloors(r.Context(), id, was.functions, next); err != nil {
			slog.Warn("sandbox provider: stamp the lowered floor of its functions", "service", id, "err", err)
		}
	}
	// What the save takes away of public endpoints (the block, a project off its list, the provider DISABLED) stops
	// now; a cluster that cannot be reached is left to the deploy sync of the next minute.
	if _, ok := functionsBlock(doc); ok && h.syncFunctionMarks != nil {
		if err := h.syncFunctionMarks(r.Context(), id); err != nil {
			slog.Warn("sandbox provider: the public marks of its functions", "service", id, "err", err)
		}
	}
	// TODO(audit): CONFIGURE/UPDATE PLATFORM audit event {setting:...}
	shapeExternalService(doc)
	httpx.OK(w, doc)
}

// runOwnedConfig are the keys of a provider's config that a platform run alone writes, for its autoscaled groups: the
// memory every placement keeps free, the requests of new control planes and how many sandbox machines there may be. The
// console sends a config block back as it read it, which may have been before the run. The same goes for
// networkApplied and tenantPath, written at a network apply and by the state sync after it: without them nobody looks for the
// tenants' path any more. And for the room for a MariaDB backup that a run wrote, by which the next one knows its own figure
// (keepStaging). Only a confirmed peer fence can change peerBlockedCidrs, only the peering routes peering, and only the
// offer route notOffered and lbHttpRouting. A form can carry an old copy.
// The last three keys record what a run removed and what it does not own.
var runOwnedConfig = [][]string{{"migration", "customerFiles"}, {"media", "offered"}, {"notOffered"}, {"lbHttpRouting"}, {"reservedPlatformMemory"}, {"cluster", "controlPlaneRequests"}, {"sandbox", "maxMachines"}, {"networkApplied"}, {"tenantPath"}, {externalservice.PVESDNReloadFailuresKey},
	{"database", platformlife.StagingRunKey}, {"network", "peerBlockedCidrs"}, {"network", "peering"}, {"sandbox", externalservice.SandboxOffSinceKey},
	{statusBeforeRemove}, {externalservice.DataGoneKey}, {platformlife.ProviderReplaced}}

// installationConfig are more such keys, on the row of a managed-services installation: a run writes that the site can give nodes
// GPUs, once its Cluster API provider for Proxmox can. On another site the installer or the operator says so (externalServiceGPUNodeGroups).
var installationConfig = [][]string{{"cluster", "gpuNodeGroups"}, {"sandbox", "templateRegistry"}, {"sandbox", "templateRegistryId"}, {"sandbox", "importWorkerImage"}, {"registry", "templateSandboxId"}}

// runsWrite reports the config of a provider that the runs of a managed-services installation still write
// (platformlife.OwnsProvider). One that the operator pointed at a cluster or store of his own keeps the marker, and no run
// comes for it any more: it is his, like a row made by hand.
func runsWrite(cfg map[string]any) bool {
	return (&externalservice.ExternalService{Config: cfg}).OwningInstallation() != ""
}

// statusBeforeRemove is the config key that says that a run takes the provider away (platformlife.DisableProvider).
const statusBeforeRemove = "platformStatusBeforeRemove"

// filledConfig are the keys the API writes by itself into a provider that has none, once (externalservice.FillRegions and
// FillLocations).
var filledConfig = [][]string{{"region"}, {externalservice.ProxmoxServiceIDKey}, {"cluster", externalservice.ProxmoxServiceIDKey}, {"sandbox", externalservice.ProxmoxServiceIDKey}}

// switchConfig are the operator's GPU and maintenance access switches. A save that leaves one as it read it
// takes the one the row has by then, or it would open again what
// somebody closed meanwhile. Two keys of config.nvidiaDriver have rules of their own for a save that changes the block
// (keepNvidiaDriver).
var switchConfig = [][]string{{"nvidiaDriver"}, {"cluster", "gpuNodeGroups"}, {"platformAccess"}}

var errSandboxCatalogChanged = httpx.NewError(http.StatusConflict, http.StatusConflict,
	"The sandbox templates changed. Reload the provider and review the list before saving again.")

var errNetworkChanged = httpx.NewError(http.StatusConflict, http.StatusConflict,
	"The network settings of this provider changed. Reload the page and review them before saving again.")

// customerGatewayOn reports config.network.customerGateway: customers may run the gateway of a network themselves.
func customerGatewayOn(cfg map[string]any) bool {
	network, _ := cfg["network"].(map[string]any)
	return network["customerGateway"] == true
}

// networkSettings is config.network as JSON without the key that only a peer fence writes, "" for none.
func networkSettings(cfg map[string]any) string {
	network, _ := cfg["network"].(map[string]any)
	network = maps.Clone(network)
	delete(network, "peerBlockedCidrs")
	if len(network) == 0 {
		return ""
	}
	return asJSON(network)
}

// Also for a page opened before the run: a save must not switch public access on past the check of its edge.
var errFunctionEdgeOwned = httpx.NewError(http.StatusConflict, http.StatusConflict,
	"config.sandbox.functions.publicEdge is set by a managed-services run only. Reload the provider before saving again.")

func sandboxCatalog(cfg map[string]any) any {
	sb, _ := cfg["sandbox"].(map[string]any)
	return sb["templates"]
}

// providerRead is what a save found in the row it read, taken before the change is applied: a value that the change left
// alone gives way to the one the row has when it is written (writeProvider).
type providerRead struct {
	provider   string
	connection string // providerConnection before the edit
	managedDB  bool   // a database provider the installation still owned at the read
	backup     string // backup destination and stored keys on a managed database provider
	status     string
	token      [2]string       // gatewayToken
	filled     []string        // the values of filledConfig
	switches   []any           // the values of switchConfig
	compute    string          // kamajiCompute
	endpoints  []string        // of a Proxmox provider
	closed     map[string]bool // the database engines that are off sale
	argocd     string          // config.argocd as JSON: the chart of new databases and clusters
	geforce    bool            // geforceOn
	templates  any             // config.templates
	catalog    any             // config.sandbox.templates
	network    string          // networkSettings
	sbSecret   any             // stored identities before the operator's edit
	functions  sandbox.FunctionsConfig
}

func readOf(doc pgdoc.M) providerRead {
	cfg, _ := doc["config"].(map[string]any)
	was := providerRead{
		provider: str(cfg["provider"]), connection: providerConnection(doc), status: str(doc["status"]), token: gatewayToken(doc), compute: kamajiCompute(cfg),
		endpoints: (&externalservice.ExternalService{Config: cfg}).PVEConfig().Endpoints(), closed: map[string]bool{}, argocd: asJSON(cfg["argocd"]),
		geforce: geforceOn(cfg), templates: cfg["templates"], catalog: sandboxCatalog(cfg), network: networkSettings(cfg),
	}
	was.functions, _ = functionsBlock(doc) // a struct: the edit may change the doc's maps in place
	was.managedDB = cfg["provider"] == "dbaas" && runsWrite(cfg)
	if was.managedDB {
		was.backup = backupSettings(doc)
	}
	if secret, ok := doc["secret"].(pgdoc.M); ok && cfg["provider"] == "sandbox" {
		was.sbSecret = maps.Clone(secret)
	}
	for _, path := range filledConfig {
		block, _ := configBlock(cfg, path)
		was.filled = append(was.filled, str(block[path[len(path)-1]]))
	}
	for _, path := range switchConfig {
		block, _ := configBlock(cfg, path)
		was.switches = append(was.switches, block[path[len(path)-1]])
	}
	for name, entry := range databaseEngines(cfg) {
		was.closed[name] = entry["closed"] == true
	}
	return was
}

var backupKeys = []string{"backupAdminAccessKey", "backupAdminSecretKey", "backupAccessKey", "backupSecretKey"}

func backupSettings(doc pgdoc.M) string {
	cfg, _ := doc["config"].(map[string]any)
	db, _ := cfg["database"].(map[string]any)
	secret, _ := doc["secret"].(map[string]any)
	settings := []any{db["backup"]}
	for _, key := range backupKeys {
		settings = append(settings, secret[key])
	}
	return asJSON(settings)
}

func asJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// databaseEngines are the entries of config.database.engines, by engine.
func databaseEngines(cfg map[string]any) map[string]map[string]any {
	db, _ := cfg["database"].(map[string]any)
	engines, _ := db["engines"].(map[string]any)
	out := map[string]map[string]any{}
	for name, e := range engines {
		if entry, ok := e.(map[string]any); ok {
			out[name] = entry
		}
	}
	return out
}

// configBlock is the map of cfg that holds the last key of path, which has one or two.
func configBlock(cfg map[string]any, path []string) (map[string]any, bool) {
	if len(path) == 1 {
		return cfg, cfg != nil
	}
	m, ok := cfg[path[0]].(map[string]any)
	return m, ok
}

// keepOmitted puts the stored link to a Proxmox provider, and what the installer said of GPUs, into a cluster or sandbox block of a
// body that does not name the key. The block replaces the stored one, and a page opened before the key was written does not
// know it. An empty value takes the link away.
func keepOmitted(c, stored map[string]any) {
	for _, path := range slices.Concat(filledConfig, switchConfig) {
		if len(path) == 1 {
			continue // merged by itself: a body without the key keeps it
		}
		from, _ := configBlock(stored, path)
		to, ok := configBlock(c, path)
		key := path[len(path)-1]
		if _, named := to[key]; ok && !named && from[key] != nil {
			to[key] = from[key]
		}
	}
	// A body that leaves the run's public edge out is not about it.
	if edge := functionEdge(stored); edge != nil {
		if sb, ok := c["sandbox"].(map[string]any); ok {
			if f := ensureMap(sb, "functions"); !hasKey(f, "publicEdge") {
				f["publicEdge"] = edge
			}
		}
	}
}

// kindChangeErr refuses a save that turns a Proxmox provider into another kind or another kind into one: the rules
// between the clusters are checked when a Proxmox provider is added, and projects and resources are bound by kind. The same
// for a provider of zones at Cloudflare: a zone row says itself where the zone is.
func kindChangeErr(c, stored map[string]any) *httpx.HTTPError {
	if herr := vaultProviderEditErr(c, stored); herr != nil {
		return herr
	}
	next, sent := c["provider"]
	if !sent {
		return nil
	}
	is, _ := next.(string)
	if was, _ := stored["provider"].(string); is != was && (slices.Contains([]string{is, was}, "proxmox") || slices.Contains([]string{is, was}, externalservice.ProviderHostedDNS)) {
		return httpx.BadRequest(fmt.Sprintf("config.provider cannot change from %q to %q: add a new provider", was, is))
	}
	return nil
}

// Vault is an installation reference, not a generic external upstream. Refuse
// creating, converting, editing or deleting one. Only a row that a Remove left
// behind, whose data is gone, can be deleted.
func vaultProviderEditErr(next, stored map[string]any) *httpx.HTTPError {
	if next["provider"] == platformlife.FeatureVault || stored["provider"] == platformlife.FeatureVault {
		return httpx.NewError(http.StatusConflict, http.StatusConflict, platformlife.ErrVaultUnavailable.Error())
	}
	return nil
}

// writeProvider runs write, the write of an operator's change of a provider, with the run's keys in doc as they are stored
// at that moment. The row is locked until then, so a run's own write (PlatformSandboxSite, PlatformRegister) comes before
// or after: doc was read earlier, with live checks in between, and would take back what a run wrote since. The same holds
// for the CSI gateway's token, which may have been minted or replaced meanwhile (csigw.Tokens.Ensure): the pair the row
// holds now goes into doc too, unless this change is about it (was is the row as this change read it). And for the keys
// the API fills in by itself (filledConfig), for the operator's switches (switchConfig), for the network block of a Proxmox
// provider (a save that changes it while another one did is refused), and for the answers about the NVIDIA driver, which have
// routes of their own (keepNvidiaDriver). A Proxmox provider that this change gives a Kubernetes provider is
// checked here, where nobody can delete it before the write; a change of the provider's Proxmox API address that says nothing
// about it has it decided again here, by the address the row holds now (movedKamajiCompute). A status that this change left alone is the
// one the row has now, and a provider whose data a run deleted for good is not switched on or pointed at something else. write
// stores doc, as a whole or in part.
func (h *Handler) writeProvider(ctx context.Context, id string, doc pgdoc.M, was providerRead, write func(ctx context.Context) error) error {
	cfg := ensureConfig(doc)
	run := h.repo.db.WithTx
	if cfg["provider"] == "kamaji" || cfg["provider"] == "proxmox" {
		run = h.compared // before the row lock, including saves by managed services
	}
	return run(ctx, func(ctx context.Context) error {
		guardReverse := h.reverseDNS != nil && (was.provider == "powerdns" || cfg["provider"] == "powerdns")
		guardRanges := h.reverseDNS != nil && cfg["provider"] == "proxmox" && networkSettings(cfg) != was.network
		if guardReverse || guardRanges {
			if err := h.lockReverseZones(ctx); err != nil {
				return err
			}
		}
		var now pgdoc.M
		found, err := h.repo.c(externalServiceCollection).GetForUpdate(ctx, id, &now)
		if err != nil {
			return err
		}
		if !found {
			return serviceNotFoundErr(id)
		}
		stored, _ := now["config"].(map[string]any)
		if herr := vaultProviderEditErr(cfg, stored); herr != nil {
			return herr
		}
		if !reflect.DeepEqual(was.catalog, sandboxCatalog(stored)) {
			return errSandboxCatalogChanged
		}
		if !sameJSONValue(functionEdge(stored), functionEdge(cfg)) {
			return errFunctionEdgeOwned
		}
		// After handover a missing engine means remove it, not keep the installation's entry.
		if was.managedDB && !runsWrite(stored) {
			return httpx.NewError(http.StatusConflict, http.StatusConflict, "Managed services no longer own this database provider. Read it again before saving")
		}
		if err := h.holdSiteZone(ctx, id, cfg, stored); err != nil {
			return err
		}
		installed, err := h.installedEngines(ctx, stored)
		if err != nil {
			return err
		}
		chosen := kamajiCompute(cfg) != was.compute
		keepStaging(stored, cfg)
		keepClosed(stored, cfg, was.closed, installed)
		if runsWrite(stored) {
			// A switch-off can remove the cluster identities after the save read them.
			// Keep the locked row's copy unless the edit or its live checks used a different one.
			if stored["provider"] == "sandbox" && !reflect.DeepEqual(was.sbSecret, now["secret"]) {
				if doc["status"] != externalservice.StatusDisabled || !reflect.DeepEqual(was.sbSecret, doc["secret"]) {
					return httpx.NewError(http.StatusConflict, http.StatusConflict, "The sandbox credentials changed. Reload the provider before saving again.")
				}
				doc["secret"] = now["secret"]
			}
			if now := stored["argocd"]; now != nil && asJSON(cfg["argocd"]) == was.argocd {
				cfg["argocd"] = now // the save left it alone, and a run writes it
			}
			if why := platformlife.SaleOnOlderChart(stored, cfg); why != "" {
				return httpx.NewError(http.StatusConflict, http.StatusConflict, why)
			}
		}
		// A switch-off drops the internal store without disabling databases. Keep a concurrent change, not
		// the old settings on every save: the operator can set an external destination after switch-off.
		if was.managedDB && backupSettings(now) != was.backup {
			if backupSettings(doc) != was.backup {
				return httpx.NewError(http.StatusConflict, http.StatusConflict, "The backup settings changed. Read them again before saving")
			}
			db, _ := stored["database"].(map[string]any)
			secret, _ := now["secret"].(map[string]any)
			keepField(db, ensureMap(cfg, "database"), "backup")
			for _, key := range backupKeys {
				keepField(secret, ensureMap(doc, "secret"), key)
			}
		}
		// The network block was checked as a whole, so it is stored as a whole: the row's own when this save left it alone.
		if cfg["provider"] == "proxmox" && networkSettings(stored) != was.network {
			if networkSettings(cfg) != was.network {
				return errNetworkChanged
			}
			keepField(stored, cfg, "network")
		}
		if guardRanges {
			if err := h.reverseRangesFree(ctx, id, cfg, stored); err != nil {
				return err
			}
		}
		keepSwitches(stored, cfg, was.switches)
		keepRunOwned(stored, cfg)
		if m, _ := cfg["media"].(map[string]any); m["offered"] == true && mediaCheckInputChanged(now, doc) {
			m["offered"] = false
		}
		keepFilled(stored, cfg, was.filled)
		keepNvidiaDriver(stored, cfg, was.geforce)
		keepField(stored, cfg, "platformAccessSource")
		if !reflect.DeepEqual(stored["platformAccess"], cfg["platformAccess"]) {
			delete(cfg, "platformAccessSource")
			audit.RecordSnapshots(ctx, pgdoc.M{"config.platformAccess": stored["platformAccess"]}, pgdoc.M{"config.platformAccess": cfg["platformAccess"]})
		}
		if status, ok := now["status"]; ok && str(doc["status"]) == was.status { // a run may have disabled the provider since
			doc["status"] = status
		}
		// While a provider is as a run took it away its rows stand for what the run deletes, so it cannot be pointed at anything
		// else: what is made there would end with them. Once its data is gone only the next install brings it back, with a
		// connection of its own. A sandbox provider can be: the time of its end is told by its kubeconfig (externalservice.SandboxOffSince).
		_, gone := (&externalservice.ExternalService{Config: stored}).DataGoneSince()
		taken := stored[statusBeforeRemove] != nil && now["status"] == externalservice.StatusDisabled && stored["provider"] != "sandbox"
		storage := stored["provider"] == platformlife.StoreProvider || stored["provider"] == "registry"
		// A save that read the old cluster before a handover must not put its kubeconfig back.
		if (storage || stored[platformlife.ProviderReplaced] != nil) && stored[platformlife.ProviderMarker] != nil && providerConnection(now) != was.connection {
			return httpx.NewError(http.StatusConflict, http.StatusConflict, "The provider connection changed. Read it again before saving")
		}
		if (gone || taken && storage) && doc["status"] != externalservice.StatusDisabled ||
			(gone || taken) && providerConnection(doc) != providerConnection(now) {
			return httpx.NewError(http.StatusConflict, http.StatusConflict, "Managed services are removing this provider or have already removed its data. For another cluster, store or registry, add a new provider")
		}
		if chosen {
			if err := h.kamajiComputeErr(ctx, cfg); err != nil {
				return err
			}
		} else if err := h.moveKamajiCompute(ctx, id, str(doc["name"]), stored, cfg); err != nil {
			return err
		}
		if pair := gatewayToken(now); gatewayToken(doc) == was.token && pair != gatewayToken(doc) {
			for i, at := range []struct{ block, key string }{{"config", "csiGatewayTokenId"}, {"secret", "csiGatewaySecret"}} {
				if m := ensureMap(doc, at.block); pair[i] == "" {
					delete(m, at.key)
				} else {
					m[at.key] = pair[i]
				}
			}
			// Made for the addresses of the row, which this save may change.
			if movedCredentialErr(sentCredentials(now), sentCredentials(doc)) != nil {
				return httpx.NewError(http.StatusConflict, http.StatusConflict, "The block volumes token changed while the addresses were being saved. Read the provider again before saving")
			}
		}
		before := &externalservice.ExternalService{ID: id, Config: stored, Secret: now["secret"], Status: str(now["status"]), Type: str(now["type"])}
		after := &externalservice.ExternalService{ID: id, Config: cfg, Secret: doc["secret"], Status: str(doc["status"]), Type: str(doc["type"])}
		if err := h.checkPeeringProvider(ctx, id, before, after); err != nil {
			return err
		}
		if h.reverseDNS != nil && before.IsPowerDNS() {
			if !guardReverse {
				return httpx.NewError(409, 409, "The provider changed. Read it again before saving")
			}
			if err := h.checkReverseRepoint(ctx, before, after); err != nil {
				return err
			}
		}
		if before.IsProxmox() && (externalservice.RawPVEObservationGeneration(before) != externalservice.RawPVEObservationGeneration(after) ||
			!reflect.DeepEqual(before.PVENetworkConfig(), after.PVENetworkConfig())) {
			if err := h.checkMetalProvider(ctx, id); err != nil {
				return err
			}
		}
		if before.IsSandbox() && sandboxMoved(h.sandboxOf(now), h.sandboxOf(doc)) {
			if err := h.FunctionEdgeFree(ctx, id); err != nil {
				return err
			}
			if err := dropFunctionEdge(doc); err != nil {
				return err
			}
		}
		nowFunctions, _ := functionsBlock(now)
		nextFunctions, _ := functionsBlock(doc)
		if err := publicAccessErr(was.functions, nowFunctions, nextFunctions); err != nil {
			return err
		}
		return write(ctx)
	})
}

// moveKamajiCompute writes what movedKamajiCompute answers into cfg, about to replace stored, with its audit event.
func (h *Handler) moveKamajiCompute(ctx context.Context, id, name string, stored, cfg map[string]any) error {
	block, ok := cfg["cluster"].(map[string]any)
	if !ok {
		return nil
	}
	at, moved, err := h.movedKamajiCompute(ctx, stored, cfg)
	was := kamajiCompute(stored)
	if err != nil || !moved || at == was {
		return err
	}
	block[externalservice.ProxmoxServiceIDKey] = at
	if h.audit == nil {
		return nil
	}
	return h.audit.Log(ctx, externalservice.Filled{ServiceID: id, Name: name, Field: "config.cluster." + externalservice.ProxmoxServiceIDKey, Value: at, Was: was}.AuditEvent())
}

// keepFilled gives cfg the filledConfig keys of stored, but for those the change set: was are the values it read. No value
// and an empty one are the same.
func keepFilled(stored, cfg map[string]any, was []string) {
	for i, path := range filledConfig {
		from, _ := configBlock(stored, path)
		to, ok := configBlock(cfg, path)
		key := path[len(path)-1]
		if !ok || str(to[key]) != was[i] {
			continue
		}
		if v, has := from[key]; has {
			to[key] = v
		} else {
			delete(to, key)
		}
	}
}

// keepStaging gives cfg the room for a MariaDB backup that stored has, unless the save is about it. A save that leaves the
// key out is not: the console never sends it. Nor is one that sends the figure of a run back with that run's own note
// beside it, when another run has written since: it was read before. 0 and null take the figure away. Before keepRunOwned,
// which puts the stored note in the place of the one that was sent.
func keepStaging(stored, cfg map[string]any) {
	to, ok := cfg["database"].(map[string]any)
	if !ok {
		return
	}
	gi, sent := to[platformlife.StagingKey]
	if sent && (gi == nil || gi == float64(0)) {
		delete(to, platformlife.StagingKey)
		return
	}
	from, _ := stored["database"].(map[string]any)
	note := fmt.Sprint(to[platformlife.StagingRunKey])
	if sent && (fmt.Sprint(gi) != note || note == fmt.Sprint(from[platformlife.StagingRunKey])) {
		return
	}
	if gi, has := from[platformlife.StagingKey]; has {
		to[platformlife.StagingKey] = gi
	} else {
		delete(to, platformlife.StagingKey)
	}
}

// installedEngines are the database engines whose operator the runs of a managed-services platform installed, for the config of
// a provider it still owns: only of these does a run write the entry. None for any other provider, and for an engine
// that the operator of the site listed, with an operator of their own or without one (FerretDB).
func (h *Handler) installedEngines(ctx context.Context, config map[string]any) ([]string, error) {
	id := (&externalservice.ExternalService{Config: config}).OwningInstallation()
	if id == "" || h.platform == nil {
		return nil, nil
	}
	in, err := h.platform.Get(ctx, id)
	if errors.Is(err, platformlife.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return in.Status.DatabaseEngines, nil
}

// keepClosed gives each database engine of cfg the `closed` that stored has, unless the save changes it: a platform run writes
// it too (platformlife, adoptCatalog), and a page that was open across an apply must not put an engine on sale again. A save
// that leaves the key out does not change it: the console never sends it. was is what the save read. The entry of an engine in
// installed (installedEngines) stays when the save leaves it out as a whole: a run wrote it, perhaps after the page was opened,
// and without it the engine's databases cannot be restored. Its sale ends with the tick, not here. Every other entry goes,
// whatever its `closed` says: to take its line out is how an operator ends its sale.
func keepClosed(stored, cfg map[string]any, was map[string]bool, installed []string) {
	now := databaseEngines(stored)
	db, _ := cfg["database"].(map[string]any)
	if engines, ok := db["engines"].(map[string]any); ok {
		for _, name := range installed {
			if _, sent := engines[name]; !sent && now[name]["closed"] != nil {
				engines[name] = now[name]
			}
		}
	}
	for name, entry := range databaseEngines(cfg) {
		if v, sent := entry["closed"]; sent && (v == true) != was[name] {
			continue
		}
		if v, has := now[name]["closed"]; has {
			entry["closed"] = v
		} else {
			delete(entry, "closed")
		}
	}
}

// keepNvidiaDriver gives cfg the operator's two answers in config.nvidiaDriver of stored, whatever a save that changes the block has
// in its place (one that does not has the stored block by now: keepSwitches), null or nothing at all: who confirmed NVIDIA's licence, which only "Add NVIDIA driver" writes (templatenvidia.go), and the
// GeForce switch, which that call and externalServiceUpdateNvidiaDriver write, when the save leaves it as it read it (was).
func keepNvidiaDriver(stored, cfg map[string]any, was bool) {
	from, _ := stored["nvidiaDriver"].(map[string]any)
	sent, _ := cfg["nvidiaDriver"].(map[string]any)
	block := maps.Clone(sent)
	if block == nil {
		block = map[string]any{}
	}
	keep := func(key string) {
		if v, ok := from[key]; ok {
			block[key] = v
		} else {
			delete(block, key)
		}
	}
	keep("licence")
	if geforceOn(cfg) == was {
		keep("geforce")
	}
	if sent != nil || len(block) > 0 {
		cfg["nvidiaDriver"] = block
	}
}

// keepSwitches gives cfg the switchConfig keys of stored, but for those the change set: was are the values it read.
func keepSwitches(stored, cfg map[string]any, was []any) {
	for i, path := range switchConfig {
		from, _ := configBlock(stored, path)
		to, ok := configBlock(cfg, path)
		key := path[len(path)-1]
		if !ok || !reflect.DeepEqual(to[key], was[i]) {
			continue
		}
		if v, has := from[key]; has {
			to[key] = v
		} else {
			delete(to, key)
		}
	}
}

// keepRunOwned gives cfg the runOwnedConfig keys of stored, and those of installationConfig on an installation's row, and takes away
// those that stored does not have.
func keepRunOwned(stored, cfg map[string]any) {
	owned := runOwnedConfig
	if runsWrite(stored) {
		owned = slices.Concat(owned, installationConfig)
	}
	for _, path := range owned {
		if path[0] == "network" && cfg["provider"] != "proxmox" {
			continue
		}
		from, to, key := stored, cfg, path[len(path)-1]
		if len(path) == 2 {
			from, _ = stored[path[0]].(map[string]any)
			if key == "templateRegistry" && str(from["templateRegistryId"]) == "" {
				continue // A legacy registry stays operator-owned until a run binds it.
			}
			block, ok := cfg[path[0]].(map[string]any)
			if !ok && from[key] != nil && (path[0] == "network" || path[0] == cfg["provider"]) {
				block = ensureMap(cfg, path[0])
			} else if !ok {
				continue // the save took the block away, or it never had one
			}
			to = block
		}
		keepField(from, to, key)
	}
}

func keepField(from, to pgdoc.M, key string) {
	if v, ok := from[key]; ok {
		to[key] = v
	} else {
		delete(to, key)
	}
}

// ensureConfig returns the doc's `config` sub-map, creating an empty one when absent or non-map
// (the stored config is always present in the practical post-create state, but we create-on-write
// to stay nil-safe).
func ensureConfig(doc pgdoc.M) pgdoc.M {
	return ensureMap(doc, "config")
}

// ensureMap returns parent[key] as a pgdoc.M, creating (and storing) an empty one when absent or not
// already a map. Handles both pgdoc.M and map[string]any (the latter from a freshly-decoded body).
func ensureMap(parent pgdoc.M, key string) pgdoc.M {
	switch m := parent[key].(type) {
	case map[string]any:
		converted := pgdoc.M(m)
		parent[key] = converted
		return converted
	default:
		m2 := pgdoc.M{}
		parent[key] = m2
		return m2
	}
}
