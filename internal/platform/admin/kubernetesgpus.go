package admin

// kubernetesgpus.go: what is missing before a customer can make a node group with GPUs, as rows of the connection test of the
// Proxmox provider that has the cards (?checks=all). Each reason is one that the request of the customer would be refused for, or
// that would bill his nodes as zero, read the same way as there (project.kamajiSettleGPUs). The setup status has the rows in its
// step for managed services, which nothing waits for.

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/kamaji"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// kubernetesGPUCheck begins the id of these rows.
const kubernetesGPUCheck = "kubernetes-gpu"

// kubernetesGPUChecks answers one row per question, none for a provider without a mapping for Kubernetes nodes. They warn and never
// fail: everything else of the provider works. Whether the smoke-test network reaches the internet, which making the node image
// needs, no read of Proxmox says. cfg is the connection that is tested, which may be one that is not saved yet; es has the mappings.
func (h *Handler) kubernetesGPUChecks(ctx context.Context, cfg pve.Config, es *externalservice.ExternalService) []PVECheck {
	if es == nil || h.esSvc == nil {
		return nil
	}
	var out []PVECheck
	row := func(id, passed string, found []string, err error) {
		c := PVECheck{ID: kubernetesGPUCheck + ":" + id, Status: checkOK, Message: passed}
		if err != nil {
			found = append(found, "This could not be checked: "+err.Error())
		}
		if len(found) > 0 {
			c.Status, c.Message = checkWarn, strings.Join(found, "\n")
		}
		out = append(out, c)
	}
	var models, mappings []string // the GPU models for Kubernetes nodes, and the mappings with their cards
	for alias, ids := range es.PVEGPUAliases() {
		for _, id := range ids {
			if es.PVEKubernetesGPUAliasOf(id) != "" {
				models, mappings = append(models, alias), append(mappings, id)
			}
		}
	}
	slices.Sort(models)
	slices.Sort(mappings)
	models = slices.Compact(models)
	marks := kubernetesGPUMarks(es)
	if len(mappings) == 0 {
		if len(marks) > 0 { // and nothing else to look at
			row("cards", "", marks, nil)
		}
		return out
	}
	ps, err := pve.NewService(cfg, es.ID, es.PVEPoolPrefix())
	if err != nil {
		row("cards", "", nil, err)
		return out
	}

	providers, passed, found, err := h.kubernetesProvidersOf(ctx, es)
	row("provider", passed, found, err)

	nodes, found, err := kubernetesGPUCards(ctx, ps, es, mappings)
	row("cards", fmt.Sprintf("Cards for Kubernetes nodes are on %s. GET /api/v1/admin/service/%s/gpu-info says who has them.", strings.Join(nodes, ", "), es.ID), append(marks, found...), err)

	found, err = nil, nil
	for _, id := range mappings {
		var lacks []string
		if lacks, err = ps.C.KubernetesGPURights(ctx, id); err != nil {
			break
		}
		found = append(found, lacks...)
	}
	if len(found) > 0 {
		found = append(found, "Run the managed-services script again as root on a node: it writes these rows for every mapping of NVIDIA cards whose id begins with k8s- "+
			"(step 2 of the Managed services page, or GET /api/v1/admin/setup/proxmox-script?managedServices=true&bootStorage=<store>). On a site of the installer: make upgrade.")
	}
	row("rights", "The portal may let the token of a cluster use the mappings.", found, err)

	found, err = kubernetesGPUImages(ctx, ps, providers, nodes)
	passed = "Every Kubernetes version on offer has a node image with the NVIDIA driver on each Proxmox node with cards."
	switch { // nothing found is no good news where nothing was looked at
	case len(providers) == 0:
		passed = "No node image was looked for: no Kubernetes provider was found that is turned on and puts the nodes of its clusters on this Proxmox."
	case len(nodes) == 0:
		passed = "Every Kubernetes version on offer has a node image with the NVIDIA driver. Whether it is on the Proxmox nodes with cards was not looked at, as no such node was found."
	}
	row("image", passed, found, err)

	found, err = nil, nil
	if !es.PVENvidiaGeForce() {
		found, err = geForceOff(ctx, ps, mappings)
	}
	row("geforce", "No card that a node group can get is one that the operator has not turned on.", found, err)

	row("price", "A flavor has these GPUs, and a price rule bills them.", h.kubernetesGPUPrices(ctx, es, providers, models), nil)
	return out
}

// kubernetesGPUMarks are the mappings of config.gpus that are marked for Kubernetes nodes and give them nothing.
func kubernetesGPUMarks(es *externalservice.ExternalService) (found []string) {
	for _, id := range es.PVEGPUMarksNotRead() {
		found = append(found, "Mapping "+id+": its kubernetes value in config.gpus is neither true nor false, so its cards go to servers. Write true or false, without quotes.")
	}
	gpus, _ := es.Config["gpus"].(map[string]any)
	for _, id := range slices.Sorted(maps.Keys(gpus)) {
		if g, _ := gpus[id].(map[string]any); g["kubernetes"] == true && es.PVEGPUAliasOf(id) == "" {
			found = append(found, "Mapping "+id+": it has no alias in config.gpus, so nobody gets its cards. Write the model, for example nvidia-3090, as in the flavors.")
		}
	}
	return found
}

// kubernetesProvidersOf are the Kubernetes providers whose clusters have their nodes on es, and what keeps these nodes from getting
// GPUs. One that the operator has closed for them is looked at like the others, or he would learn what it lacks from his customers
// once he opens it. That it is closed is as he wants it: passed names it, and so does its name in what is found.
func (h *Handler) kubernetesProvidersOf(ctx context.Context, es *externalservice.ExternalService) (out []externalservice.ExternalService, passed string, found []string, err error) {
	all, err := h.esSvc.ListByType(ctx, externalservice.TypeCloud)
	if err != nil {
		return nil, "", nil, err
	}
	var open, closed []string
	for _, p := range all {
		cfg := p.KamajiConfig()
		d := cfg.Defaults
		if !p.IsKamaji() || p.IsDisabled() || !es.MayHoldWorkers(d) {
			continue
		}
		if p.Offered(externalservice.OfferKubernetesGPUs) {
			open = append(open, p.Name)
		} else {
			closed = append(closed, p.Name)
			p.Name += " (closed by you)"
		}
		out = append(out, p)
		attached, err := platformlife.NewStore(h.repo.db, nil).NodesGetGPUs(ctx, d.PlatformInstallationID)
		switch {
		case err != nil: // and on to the next one: the other rows are about all of them
			found = append(found, p.Name+": which build of the Cluster API provider for Proxmox it has could not be checked: "+err.Error())
		case !attached && d.PlatformInstallationID != "":
			found = append(found, p.Name+": the platform runs a build of the Cluster API provider for Proxmox that ignores GPUs. Upgrade it on the Managed services page: it needs v0.9.2-pc.5 or later.")
		case !attached:
			found = append(found, p.Name+": this release brings a build of the Cluster API provider for Proxmox that ignores GPUs. Nodes get them from v0.9.2-pc.5 on.")
		case !d.GPUNodeGroups && d.PlatformInstallationID != "":
			found = append(found, p.Name+": config.cluster.gpuNodeGroups is not true. The next run of the platform writes it: press Apply this release on the Managed services page.")
		case !d.GPUNodeGroups:
			found = append(found, p.Name+": config.cluster.gpuNodeGroups is not true. On a site of the installer run make services, which brings the build v0.9.2-pc.5 or later of the Cluster API provider "+
				"for Proxmox, then make upgrade, which writes the key where it is absent. On a site made by hand look at that Deployment (capmox-system/capmox-controller-manager) first, then call PUT /api/v1/admin/service/"+p.ID+"/gpu-node-groups with {}.")
		}
		if d.Shared != nil {
			found = append(found, p.Name+": its clusters share their worker network, and get no node groups with GPUs.")
		}
		if !kamaji.ChartHasGPUs(cfg.ChartVersion) {
			found = append(found, fmt.Sprintf("%s: new clusters get the cluster chart %s, and GPUs need %s or later (config.argocd.chartVersion).", p.Name, cfg.ChartVersion, kamaji.GPUChartVersion))
		}
	}
	if len(out) == 0 {
		found = append(found, "No Kubernetes provider that is turned on puts the nodes of its clusters on this Proxmox.")
	}
	if len(open) > 0 {
		passed = "The nodes of these providers can have GPUs: " + strings.Join(open, ", ") + ". "
	}
	if len(closed) > 0 {
		passed += "Closed by you (kubernetes-gpu in config.notOffered): " + strings.Join(closed, ", ") + "."
	}
	return out, strings.TrimSpace(passed), found, nil
}

// kubernetesGPUCards are the Proxmox nodes with cards for Kubernetes nodes, sound or not, and what is wrong with the mappings.
func kubernetesGPUCards(ctx context.Context, ps *pve.Service, es *externalservice.ExternalService, mappings []string) (nodes, found []string, err error) {
	for _, id := range mappings {
		if alias := es.PVEKubernetesGPUAliasOf(id); !strings.HasPrefix(alias, "nvidia-") {
			found = append(found, "Mapping "+id+": its alias "+alias+" does not begin with nvidia-, and node groups get no other models. Correct it in config.gpus and in the flavors.")
		}
	}
	pools, err := ps.GPUPools(ctx, es.PVEKubernetesGPUAliasOf, nil, nil)
	if err != nil {
		return nil, found, err
	}
	for _, id := range mappings {
		if !slices.ContainsFunc(pools, func(p pve.GPUPool) bool { return p.MappingID == id }) {
			found = append(found, "Mapping "+id+": Proxmox does not have it, or does not show it to the token.")
		}
	}
	for _, p := range pools {
		for _, what := range p.Problems() {
			found = append(found, "Node "+p.Node+", mapping "+p.MappingID+": "+what+".")
		}
		if !slices.Contains(nodes, p.Node) {
			nodes = append(nodes, p.Node)
		}
	}
	return nodes, found, nil
}

// kubernetesGPUImages says for which versions on offer there is no node image with the driver, and on which of nodes, the ones with
// cards, it is missing.
func kubernetesGPUImages(ctx context.Context, ps *pve.Service, providers []externalservice.ExternalService, nodes []string) ([]string, error) {
	rows, err := ps.C.ClusterResources(ctx, "vm")
	if err != nil {
		return nil, err
	}
	var found []string
	for _, p := range providers {
		d := p.KamajiConfig().Defaults
		if len(d.Versions) == 0 {
			found = append(found, p.Name+": it offers no Kubernetes version (config.cluster.versions), so nobody can make a cluster there.")
		}
		for _, version := range slices.Sorted(maps.Keys(d.Versions)) {
			image, err := project.KamajiDriverImage(rows, d, version)
			var refused *httpx.HTTPError
			switch {
			case errors.As(err, &refused) && refused.Cause != nil: // the operator's own line
				found = append(found, p.Name+": "+refused.Cause.Error())
				continue
			case err != nil:
				found = append(found, fmt.Sprintf("%s: no node image with the NVIDIA driver for Kubernetes %s. Add NVIDIA driver on the Template updates page makes it. It is a published template in the pool %s with the tags pc-k8s, pc-k8s-%s and pc-k8s-os-ubuntu-2604-nvidia.",
					p.Name, version, pve.TemplatePool, strings.ReplaceAll(version, ".", "-")))
				continue
			}
			have := kamaji.ImageNodes(image)
			if lack := slices.DeleteFunc(slices.Clone(nodes), func(n string) bool { return slices.Contains(have, n) }); len(lack) > 0 {
				found = append(found, fmt.Sprintf("%s: the node image with the NVIDIA driver for Kubernetes %s is not on %s, so the cards there are not used. Add NVIDIA driver on the Template updates page makes it on each node that has the plain image.", p.Name, version, strings.Join(lack, ", ")))
			}
		}
	}
	return found, nil
}

// geForceOff names the GeForce cards of the mappings while config.nvidiaDriver.geforce is off.
func geForceOff(ctx context.Context, ps *pve.Service, mappings []string) ([]string, error) {
	cards, err := ps.DriverCards(ctx, mappings, "", true)
	if err != nil {
		return nil, err
	}
	var found []string
	if len(cards.GeForce) > 0 {
		found = append(found, "These are GeForce cards by their names, or have none: "+strings.Join(cards.GeForce, ", ")+". New node groups with their model are refused while config.nvidiaDriver.geforce is not true. "+
			"NVIDIA licenses GeForce software for cards you own and not for data centres (clause 2.8). If that fits your site, turn it on: the switch Offer the images for GeForce cards too on the GPU tab of this provider.")
	}
	if len(cards.Silent) > 0 {
		found = append(found, "Whether the cards of "+strings.Join(cards.Silent, ", ")+" are GeForce cards is not known: no answer.")
	}
	return found, nil
}

// kubernetesGPUPrices says which GPU models no customer can ask for, at all or on one of providers, and which flavors with them bill
// nothing for the GPUs.
func (h *Handler) kubernetesGPUPrices(ctx context.Context, es *externalservice.ExternalService, providers []externalservice.ExternalService, models []string) []string {
	if h.pveFlavors == nil || h.pricing == nil {
		return []string{"This could not be checked: the API has no flavors or no prices."}
	}
	flavors, err := h.pveFlavors.List(ctx, false)
	if err != nil {
		return []string{"This could not be checked: " + err.Error()}
	}
	offered := map[string][]string{} // model → the active flavors with it
	for _, f := range flavors {
		if f.Active {
			m := cloud.NormalizeGPUAlias(f.GPUModel)
			offered[m] = append(offered[m], f.Slug)
		}
	}
	var found []string
	for _, m := range models {
		if len(offered[m]) == 0 {
			found = append(found, "No active flavor has a GPU of the model "+m+", so nobody can ask for one (System, Flavors).")
			continue
		}
		for _, p := range providers {
			if allowed := p.KamajiConfig().Defaults.Flavors; len(allowed) > 0 && !slices.ContainsFunc(offered[m], func(slug string) bool { return slices.Contains(allowed, slug) }) {
				found = append(found, p.Name+": the flavors that it allows (config.cluster.flavors) have no GPU of the model "+m+". Add one of "+strings.Join(offered[m], ", ")+".")
			}
		}
	}
	unpriced, err := h.unpricedFlavorsOf(ctx, es)
	if err != nil {
		found = append(found, "Whether a price rule bills the GPUs could not be checked: "+err.Error())
	}
	for _, u := range unpriced {
		if slices.Contains(models, cloud.NormalizeGPUAlias(u.GpuModel)) {
			found = append(found, "Flavor "+u.ID+": no price rule of an enabled public plan bills its GPUs ("+u.Reason+").")
		}
	}
	return found
}
