package project

import (
	"context"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/apps"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

type AppAdminView struct {
	Name      string             `json:"name"`
	Title     string             `json:"title"`
	Summary   string             `json:"summary"`
	Version   string             `json:"version"`
	Stability string             `json:"stability"`
	Licences  []apps.Licence     `json:"licences"`
	Downloads []string           `json:"downloads"`
	Needs     []string           `json:"needs"`
	Roles     []appAdminRole     `json:"roles"`
	Enabled   bool               `json:"enabled"`
	Providers []appAdminProvider `json:"providers"`
}

type appAdminRole struct {
	Name        string    `json:"name"`
	Image       string    `json:"image"`
	Size        apps.Size `json:"size"`
	Public      bool      `json:"public"`
	Certificate bool      `json:"certificate"`
}

type appAdminProvider struct {
	ServiceID     string   `json:"serviceId"`
	Name          string   `json:"name"`
	MissingImages []string `json:"missingImages"`
	Unreachable   bool     `json:"unreachable"`
}

// AppCatalogue shows the bundles in this release, not offer rows left by another release.
func (h *Handler) AppCatalogue(ctx context.Context) ([]AppAdminView, error) {
	views := make([]AppAdminView, 0, len(h.appCatalog))
	if len(h.appCatalog) == 0 {
		return views, nil
	}
	on, err := h.appOffers(ctx)
	if err != nil {
		return nil, err
	}
	providers, err := h.esSvc.ListByType(ctx, externalservice.TypeCloud)
	if err != nil {
		return nil, err
	}
	providers = slices.DeleteFunc(providers, func(es externalservice.ExternalService) bool { return !es.IsProxmox() })
	slices.SortFunc(providers, func(a, b externalservice.ExternalService) int { return strings.Compare(a.ID, b.ID) })
	needed := map[string]bool{}
	for _, name := range slices.Sorted(maps.Keys(h.appCatalog)) {
		if h.appShipped(name) == nil {
			continue
		}
		m := &h.appCatalog[name].Manifest
		view := AppAdminView{
			Name: name, Title: m.Title, Summary: m.Summary, Version: m.Version, Stability: m.Stability,
			Licences: append([]apps.Licence{}, m.Licences...), Downloads: append([]string{}, m.Downloads...),
			Needs: append([]string{}, m.Needs...), Enabled: on[name], Providers: make([]appAdminProvider, len(providers)),
		}
		for _, role := range m.Roles {
			view.Roles = append(view.Roles, appAdminRole{role.Name, role.Image, role.Size, role.Public, role.Certificate})
			needed[role.Image] = true
		}
		views = append(views, view)
	}

	// Read each provider once, with one deadline for the whole fan-out.
	probe, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	for i := range providers {
		wg.Go(func() {
			es := &providers[i]
			catalog, err := h.pveImageCatalog(probe, es)
			available := map[string]bool{}
			for _, tpl := range catalog {
				if needed[tpl.Slug] {
					// A configured pin can outlive its template. Check it as a server create does.
					_, unavailable := h.pveResolveTemplateIn(probe, es, nil, tpl.Slug, catalog)
					available[tpl.Slug] = unavailable == nil
				}
			}
			unreachable := err != nil || probe.Err() != nil
			for _, view := range views {
				p := appAdminProvider{ServiceID: es.ID, Name: es.Name, MissingImages: []string{}, Unreachable: unreachable}
				if !unreachable {
					for _, role := range view.Roles {
						if !available[role.Image] && !slices.Contains(p.MissingImages, role.Image) {
							p.MissingImages = append(p.MissingImages, role.Image)
						}
					}
				}
				view.Providers[i] = p
			}
		})
	}
	wg.Wait()
	return views, nil
}

// SetAppOffer changes only new orders. Upsert gives concurrent operators last-write-wins semantics.
func (h *Handler) SetAppOffer(ctx context.Context, name string, enabled bool, by string) error {
	if h.appShipped(name) == nil {
		return errNoApp
	}
	return h.appOffer.Upsert(ctx, name, pgdoc.M{"enabled": enabled, "updatedAt": time.Now().UTC(), "by": by})
}
