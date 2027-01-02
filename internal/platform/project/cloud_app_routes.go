package project

import (
	"context"
	"maps"
	"net/http"
	"slices"

	"github.com/go-chi/chi/v5"

	"github.com/mutex-solutions/proxcloud/internal/apps"
	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/dnsnames"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/rbac"
	"github.com/mutex-solutions/proxcloud/internal/platform/user"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

type appLocation struct {
	ServiceID string `json:"serviceId"`
	Ready     bool   `json:"ready"`
	Why       string `json:"why"`
}

type appListing struct {
	apps.Manifest
	Group          string        `json:"group,omitempty"` // "vpn": one card for the ways to a VPN
	Icon           string        `json:"icon,omitempty"`
	CloudNameField string        `json:"cloudNameField"`
	Locations      []appLocation `json:"locations"`
}

func (h *Handler) listApps(w http.ResponseWriter, r *http.Request) {
	u, ok := h.principal(w, r)
	if !ok {
		return
	}
	p, ok := h.project(w, r, u, rbac.ProjectCloudResourceRead)
	if !ok {
		return
	}
	ctx := r.Context()
	offers := []appListing{}
	if h.appRuns {
		on, err := h.appOffers(ctx)
		if err != nil {
			h.fail(w, err)
			return
		}
		for _, name := range slices.Sorted(maps.Keys(on)) {
			if b := h.appShipped(name); b != nil {
				o := appListing{Manifest: b.Manifest, Icon: b.Icon, CloudNameField: b.Manifest.CloudNameField(), Locations: []appLocation{}}
				if apps.VPN(name) {
					o.Group = "vpn"
				}
				offers = append(offers, o)
			}
		}
	}
	ending := ""
	if len(offers) > 0 {
		ending = h.appCloudEnding(ctx)
		for _, id := range p.ServiceIDs() {
			es, err := h.esSvc.Get(ctx, id)
			if err != nil || !es.IsProxmox() {
				continue
			}
			var images []externalservice.PVETemplate
			why := ""
			switch {
			case requireOffer(es, "compute") != nil:
				why = "This location is closed to new servers."
			case h.appKeys == nil:
				why = "The portal encryption key is missing."
			case egressRefused(es):
				why = "The firewall is not enforcing the rules."
			default:
				if images, err = h.pveImageCatalog(ctx, es); err != nil {
					why = "The image catalog is unavailable."
				}
			}
			for i, o := range offers {
				reason := why
				for _, role := range o.Roles {
					if reason != "" {
						break
					}
					if o.Name == tailscaleApp {
						reason = h.vpnLocation(ctx, p, es, role.Image, images, false)
					} else if o.Name == headscaleApp {
						reason = h.headscaleLocation(ctx, p, es, role.Image, images)
					} else if !slices.ContainsFunc(images, func(t externalservice.PVETemplate) bool { return t.Slug == role.Image }) {
						reason = "Missing image: " + role.Image
					} else if role.Certificate && h.certOrders != nil && len(h.certAuthorities()) == 0 {
						reason = certNoAuthority
					}
				}
				offers[i].Locations = append(o.Locations, appLocation{id, reason == "", reason})
			}
		}
	}
	httpx.OK(w, map[string]any{"apps": offers, "cloudEnding": ending})
}

// "": the site gives no names.
func (h *Handler) appCloudEnding(ctx context.Context) string {
	if _, endings, err := h.siteZones(ctx); err == nil && len(endings) > 0 {
		return endings[0]
	}
	return ""
}

func (h *Handler) checkApp(w http.ResponseWriter, r *http.Request) {
	u, ok := h.principal(w, r)
	if !ok {
		return
	}
	p, ok := h.project(w, r, u, rbac.ProjectCloudResourceManage)
	if !ok {
		return
	}
	if !h.appRuns {
		h.fail(w, errNoApp)
		return
	}
	var req struct {
		ServiceID string         `json:"serviceId"`
		Data      map[string]any `json:"data"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxCreateBody)
	if !httpx.Decode(w, r, &req) {
		return
	}
	ctx := r.Context()
	if err := h.appAccess(ctx, u, p, req.Data); err != nil {
		h.fail(w, err)
		return
	}
	es, ok := h.serviceOfProject(w, r, p, req.ServiceID)
	if !ok {
		return
	}
	if err := h.allowDNSLookup(ctx, p.ID, "apps"); err != nil {
		h.fail(w, err)
		return
	}
	order, err := h.appCheck(ctx, u, p, es, req.Data)
	if err != nil {
		h.fail(w, err)
		return
	}
	httpx.OK(w, order)
}

// Resolve the cache id inside the authorized project, then check both ends
// of the private instance link before reading any sealed field.
func (h *Handler) appRead(ctx context.Context, projectID, rid string) (*cloud.CloudResource, *appRow, *appInstance, error) {
	row, err := h.cloud.FindByID(ctx, rid)
	if err != nil {
		return nil, nil, nil, err
	}
	if !resourceOwnedBy(row, projectID) || row.Type != cloud.TypeApp {
		return nil, nil, nil, errNoApp
	}
	a, err := appOfRow(row)
	if err != nil {
		return nil, nil, nil, err
	}
	var in appInstance
	found, err := h.appInstances.Get(ctx, a.ID, &in)
	if err != nil {
		return nil, nil, nil, err
	}
	if !found || in.ProjectID != projectID || in.RowID != row.ID || in.ServiceID != row.ServiceID {
		return nil, nil, nil, errNoApp
	}
	in.Opened = in.Opened || a.Installed // installed before opened was recorded
	return row, a, &in, nil
}

func (h *Handler) getApp(w http.ResponseWriter, r *http.Request) { h.appView(w, r, false) }
func (h *Handler) revealApp(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	h.appView(w, r, true)
}

func (h *Handler) appView(w http.ResponseWriter, r *http.Request, reveal bool) {
	perm := rbac.ProjectCloudResourceRead
	if reveal {
		perm = rbac.ProjectCloudResourceAPIAcc
	}
	u, ok := h.principal(w, r)
	if !ok {
		return
	}
	p, ok := h.project(w, r, u, perm)
	if !ok {
		return
	}
	if !h.appRuns {
		h.fail(w, errNoApp)
		return
	}
	ctx := r.Context()
	row, a, in, err := h.appRead(ctx, p.ID, chi.URLParam(r, "rid"))
	if err != nil {
		h.fail(w, err)
		return
	}
	if reveal {
		var req struct {
			What string `json:"what"`
		}
		if !httpx.Decode(w, r, &req) {
			return
		}
		h.appReveal(w, ctx, u, p, row, a, in, req.What)
		return
	}
	b, err := h.appBundle(ctx, in)
	if err != nil {
		h.fail(w, err)
		return
	}
	held, err := h.DNSNames().Held(ctx, p.ID, "app/"+a.ID)
	if err != nil {
		h.fail(w, err)
		return
	}
	todo := a.Todo
	if a.Status == "RUNNING" {
		// The run is over, but the sweep goes on with its records. Other tasks are as the run left them.
		if todo, err = h.DNSNames().Items(ctx, p.ID, "app/"+a.ID); err != nil {
			h.fail(w, err)
			return
		}
		todo = append(todo, slices.DeleteFunc(slices.Clone(a.Todo), func(i dnsnames.Item) bool { return i.Kind == "dns" })...)
	}
	elsewhere := slices.DeleteFunc(held, func(n dnsnames.HeldName) bool { return !n.Elsewhere })
	links, logins, notes := b.Manifest.Finish(a.facts(nil))
	view := h.appRunView(ctx, u, p, &b.Manifest, row, a, in)
	once := []string{}
	if !a.Installed {
		links = nil
		for _, f := range b.Manifest.Form {
			if f.Once && f.Required && slices.Contains(in.OnceGone, f.Key) && !vpnOnceOptional(a, in, f) {
				once = append(once, f.Key)
			}
		}
	} else if in.Applied != nil {
		links = in.Applied.Links
	}
	if view.HideLinks {
		links = nil
	}
	for i := range logins {
		logins[i].Password = ""
	}
	// Settings follow the installed version, and an update the new one. An installed app keeps both when it is not offered any more.
	update, updateForm, updateAccess := "", []apps.Field{}, false
	if next := h.appShipped(a.App); next != nil && apps.Newer(next.Manifest.Version, a.Version) {
		on, err := h.appOffers(ctx)
		if err != nil {
			h.fail(w, err)
			return
		}
		if on[a.App] || a.Installed {
			update, updateForm = next.Manifest.Version, append(updateForm, next.Manifest.Form...)
			updateAccess = appUsesCertificates(b) || appUsesCertificates(next)
		}
	}
	answer := map[string]any{"resource": row, "todo": append(append([]dnsnames.Item{}, todo...), view.Todo...), "links": append([]apps.Link{}, links...),
		"notes": append([]string{}, notes...), "logins": append([]apps.Login{}, logins...), "update": update, "elsewhere": elsewhere, "onceNeeded": once,
		"form": append([]apps.Field{}, b.Manifest.Form...), "updateForm": updateForm, "cloudNameField": b.Manifest.CloudNameField(), "cloudEnding": h.appCloudEnding(ctx),
		"needsApiAccess": appUsesCertificates(b), "updateNeedsApiAccess": updateAccess} // what appCertificateAccess asks of a change
	if view.VPN != nil {
		answer["vpn"] = view.VPN
	}
	httpx.OK(w, answer)
}

func (h *Handler) appReveal(w http.ResponseWriter, ctx context.Context, u *user.User, p *Project, row *cloud.CloudResource, a *appRow, in *appInstance, what string) {
	var answer any
	switch what {
	case "log":
		var log []byte
		if len(in.Log) > 0 {
			var err error
			log, err = h.appKeys.Open(in.KeyID, in.Log, in.aad("log"))
			if err != nil {
				h.fail(w, errLBCertNoKey)
				return
			}
		}
		answer = string(log)
	case "logins":
		b, err := h.appBundle(ctx, in)
		if err != nil {
			h.fail(w, err)
			return
		}
		_, generated, err := h.appOpen(in)
		if err != nil {
			h.fail(w, errLBCertNoKey)
			return
		}
		_, logins, _ := b.Manifest.Finish(a.facts(generated))
		for i, l := range logins {
			logins[i].Password = generated[l.Password]
		}
		answer = append([]apps.Login{}, logins...)
	default:
		h.fail(w, httpx.BadRequest("Choose logins or log."))
		return
	}
	if err := h.audit.Log(ctx, newCloudResourceEvent(u, p, "APP_REVEAL", what, row)); err != nil {
		h.fail(w, err)
		return
	}
	httpx.OK(w, map[string]any{what: answer})
}
