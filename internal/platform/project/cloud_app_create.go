package project

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/apps"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames"
	"github.com/mutex-solutions/proxcloud/internal/durablejobs"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/pveflavor"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

var errNoApp = httpx.NotFound("App not found")

// Check both rights before a keyed create can replay a previous answer.
func (h *Handler) appAccess(ctx context.Context, u *user.User, p *Project, data map[string]any) error {
	name := strAny(data["app"])
	b := h.appCatalog[name]
	if !h.appRuns || b == nil {
		return errNoApp
	}
	on, err := h.appOffer.Exists(ctx, pgdoc.M{"_id": name, "enabled": true})
	if err != nil {
		return err
	}
	if !on {
		return errNoApp
	}
	if !allowsUnscopedAccess(ctx) && strAny(data["keyName"]) != "" {
		return httpx.Forbidden("SSH keys belong to the account.")
	}
	return h.appCertificateAccess(ctx, u, p, b)
}

func appUsesCertificates(b *apps.Bundle) bool {
	return slices.ContainsFunc(b.Manifest.Roles, func(r apps.Role) bool { return r.Certificate })
}

func (h *Handler) appCertificateAccess(ctx context.Context, u *user.User, p *Project, bundles ...*apps.Bundle) error {
	for _, b := range bundles {
		if appUsesCertificates(b) {
			return h.policy.RequireProjectPermission(ctx, u.Sub, p, rbac.ProjectCloudResourceAPIAcc)
		}
	}
	return nil
}

// appSize is what a create would order for a role. The console prices it.
type appSize struct {
	Name       string      `json:"name"`
	FlavorID   string      `json:"flavorId"`
	DiskGiB    int         `json:"diskGiB"`
	MinDiskGiB int         `json:"minDiskGiB"`
	Storage    *appStorage `json:"storage"` // nil: known only once the server has its place
}

// appStorage is what the bill of a disk says about its storage (pve.VolumeProfileFunc).
type appStorage struct {
	Profile string `json:"profile"`
	Class   string `json:"class"`
}

// Without a profile the disk stays on the storage of the image's template. With one that has storages of several
// classes, the node decides.
func appDiskStorage(es *externalservice.ExternalService, profile string) *appStorage {
	var out *appStorage
	for _, id := range es.PVEStorageProfiles()[profile].Storages {
		s := appStorage{profile, es.PVEEffectiveStorageClass(id)}
		if out != nil && *out != s {
			return nil
		}
		out = &s
	}
	return out
}

type appOrder struct {
	Problems        []apps.Problem  `json:"problems"`
	Items           []dnsnames.Item `json:"items"`
	Sizes           []appSize       `json:"roles"`
	bundle          *apps.Bundle
	app             appRow
	form, generated apps.Secrets
	replace         map[string][]string
	keyName         string
}

func (o *appOrder) problem(field, message string) {
	o.Problems = append(o.Problems, apps.Problem{Field: field, Message: message})
}

// appCheck is read-only: placement reserves quota and may create a default
// security group, so only the create goes on to appPlanServers.
func (h *Handler) appCheck(ctx context.Context, u *user.User, p *Project, es *externalservice.ExternalService, data map[string]any) (*appOrder, error) {
	if err := refuseNewUsage(p); err != nil {
		return nil, err
	}
	if es == nil || !p.HasService(es.ID) || !es.IsProxmox() {
		return nil, httpx.NotFound("Location not found")
	}
	if err := requireOffer(es, createOffer[cloud.TypeApp]); err != nil {
		return nil, err
	}
	b := h.appCatalog[strAny(data["app"])]
	if !h.appRuns || b == nil {
		return nil, errNoApp
	}
	m := &b.Manifest
	if strAny(data["version"]) != m.Version {
		return nil, httpx.NewError(409, 409, "The app version has changed. Reload the form.")
	}
	if h.appKeys == nil {
		return nil, errLBCertNoKey
	}
	o := &appOrder{bundle: b, keyName: strAny(data["keyName"]), Problems: []apps.Problem{}, Items: []dnsnames.Item{}, Sizes: []appSize{}}
	a := &o.app
	a.App, a.Version, a.Title = m.Name, m.Version, m.Title
	var err error
	if a.Name, err = httpx.Name(strAny(data["name"])); err != nil {
		o.problem("name", err.Error())
	}
	if a.ID, err = randomHex(6); err != nil {
		return nil, err
	}
	// Decode only the order fields. In particular, keyName here and in the
	// account check must be the same exact key, not a case-insensitive alias.
	var input struct {
		Values map[string]any `json:"values"`
		Roles  map[string]struct {
			FlavorID string `json:"flavorId"`
			DiskGiB  *int   `json:"diskGiB"`
		} `json:"roles"`
		Replace   map[string][]string `json:"replace"`
		CloudName bool                `json:"cloudName"`
	}
	if decodeInto(data, &input) != nil {
		o.problem("data", "Check the format of the app settings.")
		return o, nil
	}
	if input.CloudName {
		if input.Values == nil {
			input.Values = map[string]any{}
		}
		if err := h.appChooseName(ctx, o, input.Values); err != nil {
			return nil, err
		}
	}
	var problems []apps.Problem
	a.Values, o.form, problems = m.CheckForm(input.Values, nil)
	o.Problems = append(o.Problems, problems...)
	if o.keyName != "" {
		if _, key, err := h.pveKeypair(ctx, es.ID, cmp.Or(u.ID, u.Sub), o.keyName); err != nil || key == "" {
			o.problem("keyName", "Choose one of your SSH keys.")
		}
	}
	flavors, err := h.pveFlavors.List(ctx, true)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(flavors, func(x, y pveflavor.Flavor) int {
		return cmp.Or(cmp.Compare(x.VCPUs, y.VCPUs), cmp.Compare(x.RAMMb, y.RAMMb), cmp.Compare(x.DiskGb, y.DiskGb), cmp.Compare(x.Slug, y.Slug))
	})
	demand := pveQuotaDemand{Servers: len(m.Roles)}
	for _, r := range m.Roles {
		if r.Public {
			demand.FloatingIPs++
		}
		role := input.Roles[r.Name]
		delete(input.Roles, r.Name)
		field := "roles." + r.Name + "."
		tpl, herr := h.pveResolveTemplate(ctx, es, p, r.Image)
		disk := r.Size.DiskGiB
		if herr != nil {
			o.problem(field+"image", "This location lacks the required image: "+r.Image)
		} else {
			disk = max(disk, tpl.MinDiskGb)
		}
		minDisk := disk
		if size := role.DiskGiB; size != nil {
			if *size < disk || int64(*size) > math.MaxInt64>>30 {
				o.problem(field+"diskGiB", fmt.Sprintf("Choose a valid disk size of at least %d GiB.", disk))
			} else {
				disk = *size
			}
		}
		i := slices.IndexFunc(flavors, func(f pveflavor.Flavor) bool {
			return (role.FlavorID == "" || role.FlavorID == f.Slug) && f.GPUCount == 0 && f.VCPUs >= r.Size.VCPU && f.RAMMb >= r.Size.MemoryMiB
		})
		if i < 0 {
			o.problem(field+"flavorId", "Choose an active flavor without a GPU that meets the app's CPU and memory requirements.")
			continue
		}
		f := flavors[i]
		a.Roles = append(a.Roles, appRole{Name: r.Name, FlavorID: f.Slug, DiskGiB: disk})
		if herr == nil { // without the image the size of the disk is not known
			o.Sizes = append(o.Sizes, appSize{r.Name, f.Slug, disk, minDisk, appDiskStorage(es, cmp.Or(f.StorageProfile, es.PVEDefaultStorageProfile()))})
		}
		demand.VCPUs += f.VCPUs
		demand.RAMMb += f.RAMMb
		demand.DiskGb += disk
	}
	if len(input.Roles) != 0 {
		o.problem("roles", "Unknown app role.")
	}
	if demand.FloatingIPs > 0 {
		a.PublicNetworkID = strAny(data["publicNetworkId"])
		if n := pveAllowedPublicNetwork(es, p, a.PublicNetworkID); n == nil || n.Gateway == "" {
			o.problem("publicNetworkId", "Choose a public network available to this project.")
		}
	}
	if herr := h.enforcePVEQuota(ctx, p, es, demand); herr != nil {
		o.problem("roles", herr.Msg)
	}
	ps, err := h.pveFor(es)
	if err != nil || ps == nil {
		return nil, errLocationOff
	}
	if reason, _, err := ps.C.FirewallNotEnforcing(ctx); err != nil || reason != "" {
		o.problem("serviceId", "The location's firewall is off or could not be checked.")
	}
	bridge, herr := h.pveResolveBridge(ctx, es, p, map[string]any{"networkIds": []any{data["networkId"]}})
	if herr != nil || bridge == "" {
		o.problem("networkId", "Choose one of this project's networks at this location.")
	} else {
		a.NetworkID = bridge
		if len(m.Roles) > 1 {
			zone, found, err := ps.SDNZoneOf(ctx, bridge)
			if err != nil || !found || zone == "" {
				o.problem("networkId", "The network could not be checked.")
			} else if zone == "simple" {
				return nil, httpx.NewError(409, 409, "Several servers are not possible yet on this network.")
			}
		}
		pool, err := h.serverIPPool(ctx, ps, bridge, "")
		if err != nil || pool == nil && (demand.FloatingIPs > 0 || len(m.Roles) > 1) {
			o.problem("networkId", "Choose a network where the platform can assign the addresses.")
		}
	}
	if len(problems) == 0 {
		if o.generated, err = m.Generate(nil, nil); err != nil {
			return nil, err
		}
		h.appPreview(ctx, p.ID, o, input.Replace)
	}
	return o, nil
}

func (h *Handler) appChooseName(ctx context.Context, o *appOrder, values map[string]any) error {
	field := o.bundle.Manifest.CloudNameField()
	_, endings, err := h.siteZones(ctx)
	if err != nil {
		return httpx.NewError(503, 503, "Cloud names are unavailable.")
	}
	if _, sent := values[field]; sent || field == "" || len(endings) == 0 {
		o.problem("cloudName", "Choose a cloud name only where offered and leave out the host name.")
		return nil
	}
	suffix, err := randomHex(3)
	if err != nil {
		return err
	}
	label := seedHostname(o.app.Name)
	o.app.CloudName = strings.TrimRight(label[:min(len(label), 56)], "-") + "-" + suffix + "." + endings[0]
	values[field] = o.app.CloudName
	return nil
}

func (h *Handler) appPreview(ctx context.Context, projectID string, o *appOrder, replace map[string][]string) {
	a, m := &o.app, &o.bundle.Manifest
	owner := "app/" + a.ID
	facts := a.facts(o.generated)
	labels := map[string]string{}
	for _, role := range m.Roles {
		if role.Public && facts.Roles[role.Name].PublicIP == "" {
			ip := fmt.Sprintf("192.0.2.%d", len(labels)+1)
			labels[ip] = "the public address of " + role.Name
			facts.Roles[role.Name] = apps.RoleFacts{PublicIP: ip}
		}
		if !role.Certificate {
			continue
		}
		ask := CertificateAsk{Names: m.CertificateNames(role.Name, a.Values)}
		var items []dnsnames.Item
		var err error
		if a.CloudName == "" {
			items, err = h.CertificateCheck(ctx, projectID, owner+"/"+role.Name, ask)
		} else if err = h.certAsk(owner+"/"+role.Name, &ask); err == nil {
			// The site has not assigned the name yet. Check capacity and the
			// authority, not whether this project can already prove the name.
			_, _, err = h.certFor(ctx, projectID, owner+"/"+role.Name, ask)
		}
		if err != nil {
			o.problem("certificate", "A certificate for this app is not available.")
		} else {
			o.Items = append(o.Items, items...)
		}
	}
	if a.CloudName != "" || len(m.Records) == 0 {
		return
	}
	wants, err := m.DNS(facts)
	if err != nil {
		o.problem("dns", "Check the names and record values for this app.")
		return
	}
	items, err := h.DNSNames().Check(ctx, projectID, owner, wants)
	if err != nil {
		o.problem("dns", "The DNS records could not be checked.")
		return
	}
	for _, it := range items {
		for i, v := range it.Values {
			if v.Label == "Value" { // never change the live values under "There now"
				for ip, label := range labels {
					it.Values[i].Value = strings.ReplaceAll(it.Values[i].Value, ip, label)
				}
			}
		}
		// Keep the customer's exact values, not the result of another lookup.
		// DNS checks them again against the live record at write time.
		if values := replace[it.ID]; len(values) > 0 {
			if o.replace == nil {
				o.replace = map[string][]string{}
			}
			o.replace[it.ID] = values
		}
		o.Items = append(o.Items, it)
	}
}

// A failed plan or transaction releases every hold. On commit the ordinary
// server jobs own them. No user-supplied server options are forwarded.
func (h *Handler) appPlanServers(ctx context.Context, u *user.User, p *Project, es *externalservice.ExternalService, a *appRow, m *apps.Manifest, keyName string) ([]*pveServerPlan, func(), error) {
	var plans []*pveServerPlan
	var holds []func()
	release := func() {
		for _, give := range holds {
			give()
		}
	}
	for _, role := range a.Roles {
		i := slices.IndexFunc(m.Roles, func(r apps.Role) bool { return r.Name == role.Name })
		if i < 0 {
			release()
			return nil, nil, errors.New("unknown app role")
		}
		r := m.Roles[i]
		data := map[string]any{"name": seedHostname(a.Name + "-" + r.Name), "imageId": r.Image, "flavorId": role.FlavorID,
			"rootVolume": map[string]any{"sizeGiB": role.DiskGiB}, "keyName": keyName, "networkIds": []any{a.NetworkID}, "egressPolicy": "deny"}
		plan, _, give, err := h.pvePlanServer(ctx, u, p, es, data, nil)
		if err != nil {
			release()
			var he *httpx.HTTPError
			if errors.As(err, &he) {
				return nil, nil, he.WithCause(nil)
			}
			return nil, nil, httpx.NewError(503, 503, "The app server could not be planned.")
		}
		holds = append(holds, give)
		spec := plan.Req.Spec
		if plan.Req.Bridge != a.NetworkID || plan.Pool == nil && (r.Public || len(m.Roles) > 1) || spec.GPUCount != 0 || spec.VCPUs < r.Size.VCPU || spec.RAMMb < r.Size.MemoryMiB {
			release()
			return nil, nil, httpx.NewError(409, 409, "The network or flavor changed. Check the app settings again.")
		}
		plan.Req.SecurityGroups = nil
		plans = append(plans, plan)
	}
	return plans, release, nil
}

func (h *Handler) pveCreateApp(w http.ResponseWriter, r *http.Request, u *user.User, p *Project, es *externalservice.ExternalService, data map[string]any) {
	ctx := r.Context()
	o, err := h.appCheck(ctx, u, p, es, data)
	if err != nil {
		h.fail(w, err)
		return
	}
	if len(o.Problems) > 0 {
		h.fail(w, httpx.BadRequest("Check the app settings.").WithDetails(map[string]any{"problems": o.Problems}))
		return
	}
	a := &o.app
	in := appInstance{ID: a.ID, ProjectID: p.ID, ServiceID: es.ID, Bundle: o.bundle.Digest, Replace: o.replace,
		By: u.Sub, ByName: u.FullName(), ByServiceAccount: u.ServiceAccount, Credential: u.Credential}
	if err := h.appSeal(&in, o.form, o.generated); err != nil {
		h.fail(w, errLBCertNoKey)
		return
	}
	if err := h.cloud.Ensure(ctx); err != nil {
		h.fail(w, err)
		return
	}
	plans, release, err := h.appPlanServers(ctx, u, p, es, a, &o.bundle.Manifest, o.keyName)
	if err != nil {
		h.fail(w, err)
		return
	}
	now := time.Now().UTC()
	row := &cloud.CloudResource{ExternalID: "app-" + a.ID, ProjectID: p.ID, ServiceID: es.ID, Type: cloud.TypeApp, Region: h.pveRegion(p, es), CreatedAt: &now, Info: &cloud.Info{CreatedAt: &now, UpdatedAt: &now}}
	err = h.appInstances.DB().WithTx(ctx, func(tc context.Context) error {
		live, err := h.svc.repo.findForUpdate(tc, p.ID)
		if err != nil {
			return err
		}
		if live == nil || !live.HasService(es.ID) || refuseNewUsage(live) != nil {
			return cloud.ErrRowGone
		}
		if err := h.appSaveBundle(tc, o.bundle); err != nil {
			return err
		}
		// A child must neither bind the app's key nor mark its attempt queued.
		child := context.WithValue(tc, createAttemptKey{}, (*createAttempt)(nil))
		for i, plan := range plans {
			in.SSHKey = plan.Req.SSHKeys
			server, err := h.pveEnqueueServer(child, p, es, plan)
			if err != nil {
				return err
			}
			a.Roles[i].ServerRowID = server.ID
		}
		if err := h.appQueueRun(tc, row, a, &in, "install"); err != nil {
			return err
		}
		inserted, err := h.cloud.InsertIfAbsent(tc, row)
		if err != nil {
			return err
		}
		if !inserted {
			return durablejobs.ErrConflict
		}
		row, err = h.cloud.FindByServiceIDAndExternalID(tc, es.ID, row.ExternalID)
		if err != nil {
			return err
		}
		if row == nil {
			return cloud.ErrRowGone
		}
		in.RowID = row.ID
		if _, err := h.appInstances.InsertOne(tc, &in); err != nil {
			return err
		}
		return h.bindQueuedCreate(tc, row, in.Run.JobID, now)
	})
	if err != nil {
		release()
		h.fail(w, httpx.NewError(503, 503, "The app could not be recorded. Try again."))
		return
	}
	if attempt, _ := ctx.Value(createAttemptKey{}).(*createAttempt); attempt != nil {
		attempt.queued = true
	}
	httpx.Raw(w, http.StatusAccepted, httpx.Response[cloud.CloudResource]{Data: row})
}
