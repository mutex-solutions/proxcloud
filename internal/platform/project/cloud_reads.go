package project

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// resolveForMember loads the member-scoped project (404 otherwise) + the caller, for the
// cloud read endpoints (resolves project + user + membership), and requires
// project:cloud_resource:read like every other cloud read: membership alone would show the
// project's resources to a custom role that was never given them.
func (h *Handler) resolveForMember(w http.ResponseWriter, r *http.Request) (*user.User, *Project, bool) {
	u, ok := h.principal(w, r)
	if !ok {
		return nil, nil, false
	}
	p, ok := h.project(w, r, u, rbac.ProjectCloudResourceRead)
	if !ok {
		return nil, nil, false
	}
	return u, p, true
}

// resourceCounts returns per-type cloud-resource counts + TOTAL.
// Empty project → {"TOTAL":0}. Reads the cloudResource cache (not the live cloud).
func (h *Handler) resourceCounts(w http.ResponseWriter, r *http.Request) {
	_, p, ok := h.resolveForMember(w, r)
	if !ok {
		return
	}
	// The menu needs raw list sizes even when no enabled provider can carry them in resource-types.
	if r.URL.Query().Has("location") || r.URL.Query().Get("includeDefaultGroups") == "true" {
		_, elsewhere, err := h.listLocation(r, p)
		if err != nil {
			h.fail(w, err)
			return
		}
		byService, err := h.cloud.CountsByService(r.Context(), p.ID)
		if err != nil {
			h.fail(w, err)
			return
		}
		httpx.OK(w, locationCounts(byService, elsewhere))
		return
	}
	counts, err := h.cloud.CountByType(r.Context(), p.ID)
	if err != nil {
		h.fail(w, err)
		return
	}
	httpx.OK(w, counts)
}

// ProjectStats has 30 long fields (all emitted, 0 for a fresh project).
// Cloud-typed counts from the project's resources, identity counts from the
// user's, unpaidBills from SENT bills (0 where another organization owns the paying profile and the caller may not
// read its bills there). edges/hostingAccounts have no backing type → 0.
type ProjectStats struct {
	Servers                int64 `json:"servers"`
	Volumes                int64 `json:"volumes"`
	Zones                  int64 `json:"zones"`
	SSHKeys                int64 `json:"sshKeys"`
	Edges                  int64 `json:"edges"`
	Images                 int64 `json:"images"`
	HostingAccounts        int64 `json:"hostingAccounts"`
	Networks               int64 `json:"networks"`
	FloatingIPs            int64 `json:"floatingIps"`
	Routers                int64 `json:"routers"`
	Clusters               int64 `json:"clusters"`
	Ports                  int64 `json:"ports"`
	SecurityGroups         int64 `json:"securityGroups"`
	Subnets                int64 `json:"subnets"`
	LoadBalancers          int64 `json:"loadBalancers"`
	ObjectStorages         int64 `json:"objectStorages"`
	UnpaidBills            int64 `json:"unpaidBills"`
	ApplicationCredentials int64 `json:"applicationCredentials"`
	Credentials            int64 `json:"credentials"`
	Users                  int64 `json:"users"`
	Stacks                 int64 `json:"stacks"`
	ShareGroups            int64 `json:"shareGroups"`
	ShareGroupSnapshots    int64 `json:"shareGroupSnapshots"`
	Shares                 int64 `json:"shares"`
	ShareSnapshots         int64 `json:"shareSnapshots"`
	SecurityServices       int64 `json:"securityServices"`
	ShareNetworks          int64 `json:"shareNetworks"`
	VolumeSnapshots        int64 `json:"volumeSnapshots"`
	VolumeBackups          int64 `json:"volumeBackups"`
	BareMetalServers       int64 `json:"bareMetalServers"`
}

// resourceStats returns the project's ProjectStats.
func (h *Handler) resourceStats(w http.ResponseWriter, r *http.Request) {
	u, p, ok := h.resolveForMember(w, r)
	if !ok {
		return
	}
	proj, err := h.cloud.CountsForProject(r.Context(), p.ID)
	if err != nil {
		h.fail(w, err)
		return
	}
	idn, err := h.cloud.CountsForUser(r.Context(), u.ID)
	if err != nil {
		h.fail(w, err)
		return
	}
	bpID := p.BillingProfileID
	if bpID == "" {
		o, err := h.orgSvc.FindOrganization(r.Context(), p.OrganizationID)
		if err != nil {
			h.fail(w, err)
			return
		}
		if o != nil {
			bpID = o.BillingProfileID
		}
	}
	var unpaid int64
	if bpID != "" {
		mayRead, err := h.mayReadPayer(r.Context(), u.Sub, p, bpID, rbac.BillingProfileReadInvoices)
		if err != nil {
			h.fail(w, httpx.AccessUnchecked(err))
			return
		}
		if !mayRead {
			bpID = ""
		}
	}
	if bpID != "" {
		if unpaid, err = h.billing.CountSentBills(r.Context(), bpID); err != nil {
			h.fail(w, err)
			return
		}
	}
	httpx.OK(w, ProjectStats{
		Servers:                proj[cloud.TypeServer],
		Volumes:                proj[cloud.TypeVolume],
		Zones:                  proj[cloud.TypeDNSZone],
		Images:                 proj[cloud.TypeImage],
		Clusters:               proj[cloud.TypeKubernetesCluster],
		Networks:               proj[cloud.TypeNetwork],
		LoadBalancers:          proj[cloud.TypeLoadBalancer],
		FloatingIPs:            proj[cloud.TypeFloatingIP],
		Routers:                proj[cloud.TypeRouter],
		Ports:                  proj[cloud.TypePort],
		SecurityGroups:         proj[cloud.TypeSecurityGroup],
		Subnets:                proj[cloud.TypeSubnet],
		ObjectStorages:         proj[cloud.TypeBucket],
		Stacks:                 proj[cloud.TypeStack],
		Shares:                 proj[cloud.TypeShare],
		ShareGroups:            proj[cloud.TypeShareGroup],
		ShareNetworks:          proj[cloud.TypeShareNetwork],
		ShareGroupSnapshots:    proj[cloud.TypeShareSnapshotGroup],
		ShareSnapshots:         proj[cloud.TypeShareSnapshot],
		SecurityServices:       proj[cloud.TypeShareSecurityService],
		VolumeBackups:          proj[cloud.TypeVolumeBackup],
		VolumeSnapshots:        proj[cloud.TypeVolumeSnapshot],
		BareMetalServers:       proj[cloud.TypeBaremetalServer],
		SSHKeys:                idn[cloud.TypeKeypair],
		ApplicationCredentials: idn[cloud.TypeApplicationCred],
		Users:                  idn[cloud.TypeUser],
		Credentials:            idn[cloud.TypeCredential],
		UnpaidBills:            unpaid,
	})
}

// serviceResourceTypes maps a service name (externalService.config.services key) to the
// CloudResourceTypes its provider serves — the basis for a location's resourceTypes list.
var serviceResourceTypes = map[string][]string{
	"compute":      {cloud.TypeServer, cloud.TypeBaremetalServer, cloud.TypeKeypair, cloud.TypeServerGroup},
	"network":      {cloud.TypeNetwork, cloud.TypeSubnet, cloud.TypeRouter, cloud.TypePort, cloud.TypeFloatingIP, cloud.TypeSecurityGroup},
	"volumev3":     {cloud.TypeVolume, cloud.TypeVolumeSnapshot, cloud.TypeVolumeBackup},
	"image":        {cloud.TypeImage},
	"kubernetes":   {cloud.TypeKubernetesCluster}, // Kamaji managed k8s (the kamaji provider's only slug)
	"database":     {cloud.TypeDatabaseCluster},   // Managed databases (the dbaas provider's only slug)
	"object-store": {cloud.TypeBucket},
	"registry":     {cloud.TypeRegistry},
	"shares":       {cloud.TypeShare},   // TrueNAS NFS/SMB
	"dns":          {cloud.TypeDNSZone}, // PowerDNS, or a zone at Cloudflare
	"sandbox":      {cloud.TypeSandbox}, // gVisor sandboxes (the sandbox provider's only slug)
}

func regionResourceTypes(es *externalservice.ExternalService, region string, services map[string]any) []string {
	seen := map[string]bool{}
	types := []string{}
	for name, regions := range services {
		enabled, _ := regions.(map[string]any)
		if enabled[region] != true {
			continue
		}
		for _, kind := range serviceResourceTypes[name] {
			if !seen[kind] {
				seen[kind] = true
				types = append(types, kind)
			}
		}
	}
	// Tenant load balancers need explicit Proxmox compute and network switches, not region display metadata.
	if len(services) > 0 && !es.IsDisabled() && es.IsProxmox() && !seen[cloud.TypeLoadBalancer] &&
		es.ServiceEnabledInRegion("compute", region) && es.ServiceEnabledInRegion("network", region) &&
		es.Offered(createOffer[cloud.TypeLoadBalancer]) {
		types = append(types, cloud.TypeLoadBalancer)
	}
	return types
}

// projectProviders resolves the same service links for lists and their counts. A disabled provider still names a
// location, but its rows, like those of a missing or unassigned provider, are never excluded from a list.
type projectProvider struct {
	*externalservice.ExternalService
	location string
}

func (h *Handler) projectProviders(r *http.Request, p *Project) ([]projectProvider, error) {
	return h.projectProvidersContext(r.Context(), p)
}

func (h *Handler) projectProvidersContext(ctx context.Context, p *Project) ([]projectProvider, error) {
	var providers []projectProvider
	if h.esSvc == nil {
		return nil, nil
	}
	for _, id := range p.ServiceIDs() {
		es, err := h.esSvc.Get(ctx, id)
		if errors.Is(err, externalservice.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		at, err := h.esSvc.LocationOf(ctx, es)
		if err != nil {
			return nil, err
		}
		providers = append(providers, projectProvider{es, at})
	}
	return providers, nil
}

func otherLocations(providers []projectProvider, at string) []string {
	var elsewhere []string
	for _, es := range providers {
		if at != "" && es.location != "" && es.location != at && !es.IsDisabled() {
			elsewhere = append(elsewhere, es.ID)
		}
	}
	return elsewhere
}

func locationCounts(byService map[string]map[string]int64, elsewhere []string) map[string]int64 {
	counts := map[string]int64{"TOTAL": 0}
	for id, byType := range byService {
		if slices.Contains(elsewhere, id) {
			continue
		}
		for typ, n := range byType {
			counts[typ] += n
			counts["TOTAL"] += n
		}
	}
	return counts
}

// resourceTypes keeps attachment order: clients that don't have a location switch yet still take the first provider.
func (h *Handler) resourceTypes(w http.ResponseWriter, r *http.Request) {
	u, p, ok := h.resolveForMember(w, r)
	if !ok {
		return
	}
	if p.Status != "ENABLED" || h.esSvc == nil {
		httpx.List(w, r, []any{})
		return
	}
	// Look up each extra permission at most once, and only for projects with a location that needs it.
	var unchecked error
	may := func(permKey string) bool {
		allowed, err := h.policy.HasProjectPermission(r.Context(), u.Sub, p, permKey)
		unchecked = cmp.Or(unchecked, err)
		return err == nil && allowed
	}
	canShowS3 := sync.OnceValue(func() bool {
		return may(rbac.ProjectCloudResourceAPIAcc) && !slices.Contains(h.svc.HiddenServices(r.Context()), "object-store")
	})
	canManage := sync.OnceValue(func() bool { return may(rbac.ProjectCloudResourceManage) })
	providers, err := h.projectProviders(r, p)
	if err != nil {
		h.fail(w, err)
		return
	}
	byService, err := h.cloud.CountsByService(r.Context(), p.ID)
	if err != nil {
		h.fail(w, err)
		return
	}
	orders := map[[2]string]int{}
	if h.svc.platformcfg != nil {
		if cfg, _ := h.svc.platformcfg.FindDefault(r.Context()); cfg != nil {
			for _, region := range cfg.Regions {
				orders[[2]string{region.ServiceID, region.Region}] = region.Order
			}
		}
	}
	// A linked service can precede its compute provider. Read the label from the bound region, not a signing region.
	compute := map[string]*externalservice.ExternalService{}
	counts := map[string]map[string]int64{}
	locations := 0
	for _, provider := range providers {
		if provider.IsProxmox() {
			compute[provider.ID] = provider.ExternalService
		}
		if !provider.IsDisabled() && counts[provider.location] == nil {
			counts[provider.location] = locationCounts(byService, otherLocations(providers, provider.location))
			if provider.location != "" {
				locations++
			}
		}
	}
	out := []map[string]any{}
	var closed []map[string]any
	for _, provider := range providers {
		es, at := provider.ExternalService, provider.location
		if es.IsDisabled() {
			continue
		}
		services, _ := es.Config["services"].(map[string]any)
		regions, _ := es.Config["regions"].(map[string]any)
		if es.IsProxmox() {
			region := h.pveRegion(p, es)
			regions = map[string]any{region: regions[region]}
		}
		// A ceph-s3 provider carries a single config.region (its RGW zonegroup) instead of a
		// regions map. Without this synthetic entry it contributes NO location, and the client's cloud
		// scope (x-service-id / x-region-id) is never resolved — the whole Object storage page stays empty.
		if len(regions) == 0 && (es.IsObjectStore() || es.IsTrueNAS() || es.ServesDNS() || es.IsRegistry()) {
			if r := es.CephRegion(); r != "" {
				regions = map[string]any{r: map[string]any{}}
			}
		}
		// A managed provider can be the project's only way back to its rows at this location.
		retained := at != "" && len(byService[es.ID]) > 0
		if retained && len(regions) == 0 {
			regions = map[string]any{p.ServiceRegion(es.ID): nil}
			services = nil // a removed region offers nothing
		}
		for regionName, rcfgAny := range regions {
			rcfg, _ := rcfgAny.(map[string]any)
			types := regionResourceTypes(es, regionName, services)
			if len(types) == 0 && !es.IsProxmox() && !retained {
				continue
			}
			labelRegion := regionName
			order := orders[[2]string{es.ID, regionName}]
			if at != "" && at != es.ID {
				// A project can use managed services without being attached to their Proxmox.
				if _, read := compute[at]; !read {
					compute[at], _ = h.esSvc.Get(r.Context(), at)
				}
				if host := compute[at]; host != nil && host.IsProxmox() {
					region := h.pveRegion(p, host)
					order = orders[[2]string{at, region}]
					if locations > 1 { // with no switch, preserve the service's existing label
						regions, _ := host.Config["regions"].(map[string]any)
						labelRegion = region
						rcfg, _ = regions[region].(map[string]any)
					}
				}
			}
			name, _ := rcfg["name"].(string)
			if name == "" {
				name = labelRegion
			}
			country, _ := rcfg["country"].(string)
			displayName, _ := rcfg["displayName"].(string)
			location := map[string]any{
				"counts": counts[at], "order": order,
				"name": name, "country": country, "displayName": displayName,
				"serviceName": es.Name, "serviceId": es.ID, "region": regionName,
				// provider ("proxmox" | "ceph-s3" | …) lets the create form label which backend a
				// location belongs to.
				"provider":      es.Provider(),
				"resourceTypes": types,
			}
			if at != "" {
				location["location"] = at
			}
			if endpoint, signing := s3LocationEndpoint(es, p, h.defaultRegion, regionName, types, canShowS3); endpoint != "" {
				location["s3Endpoint"], location["s3Region"] = endpoint, signing
			}
			// What a caller with project:cloud_resource:manage can do with the HTTP rules and cookie sessions of the load
			// balancers on this provider: "edit" them, or only "clear" them once the operator has closed the offer. Left out
			// for other callers and where it was never offered. It is for display: a save checks the offer itself. Closing
			// the offer of new load balancers does not change it.
			if open, set := es.Config["lbHttpRouting"].(bool); set && es.IsProxmox() && canManage() {
				location["lbHttpRouting"] = "clear"
				if open {
					location["lbHttpRouting"] = "edit"
				}
			}
			if es.IsKamaji() {
				// The Proxmox of the workers: sizes, quota and networks of a cluster belong to it. Left out when the
				// project has none for it, or several and nothing names one: a create is refused then.
				if compute, err := h.kamajiCompute(r.Context(), p, es.KamajiConfig().Defaults); err == nil {
					location["computeServiceId"] = compute.ID
				}
			}
			if len(types) == 0 {
				// Keep every enabled location, even an empty one. Old clients still see an offering first.
				closed = append(closed, location)
			} else {
				out = append(out, location)
			}
		}
	}
	if unchecked != nil {
		h.fail(w, unchecked)
		return
	}
	httpx.List(w, r, append(out, closed...))
}

// s3LocationEndpoint returns the S3 endpoint of a location and the region its requests are signed with: the one of
// tryTenantClient and CephConfig, which can differ from the location's key (ObjectStoreEnabled). With several regions
// on the row only the location that carries the signing region gets the endpoint; with one there is no doubt. A location
// never needs the project's access keys, the provider's admin URL or website URL.
func s3LocationEndpoint(es *externalservice.ExternalService, p *Project, fallback, region string, types []string, allowed func() bool) (endpoint, signing string) {
	if !es.IsObjectStore() || !slices.Contains(types, cloud.TypeBucket) || !allowed() {
		return "", ""
	}
	signing = p.ServiceRegion(es.ID)
	if signing == "" {
		signing = fallback
	}
	if signing == "" {
		signing = es.CephRegion()
	}
	if signing == "" || (signing != region && len(es.RegionNames()) != 1) {
		return "", ""
	}
	endpoint = strings.TrimRight(es.S3Endpoint(), "/")
	u, err := url.Parse(endpoint)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.User != nil || strings.ContainsAny(endpoint, "?#") {
		return "", ""
	}
	return endpoint, signing
}
