package project

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/cloud/runners"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
	"github.com/mutex-solutions/proxcloud/internal/templateupdates"
)

// RunnerSiteRequest is what only the operator knows of a site. The rest of its record is read from the installation.
type RunnerSiteRequest struct {
	ServiceID     string            `json:"serviceId"`
	Nodes         []string          `json:"nodes"`
	CIDR          string            `json:"cidr"`
	Gateway       string            `json:"gateway"`
	Resolver      string            `json:"resolver"`
	Deny          []string          `json:"deny"`
	PoolLimit     int               `json:"poolLimit"`
	SiteLimit     int               `json:"siteLimit"`
	MaxCreating   int               `json:"maxCreating"`
	Organizations []string          `json:"organizations"`
	Cases         []runnerGateProof `json:"cases"` // of every node
}

// RunnerSiteProblem is one failed check and what to do about it.
type RunnerSiteProblem struct {
	Check   string `json:"check"`
	Message string `json:"message"`
}

// RunnerSiteDraft is the record and its commitment, or the problems that keep the site from being admitted.
type RunnerSiteDraft struct {
	Problems   []RunnerSiteProblem `json:"problems"`
	SiteFile   *runnerEvidenceDoc  `json:"siteFile,omitempty"`
	Commitment string              `json:"commitment,omitempty"`
}

// DraftRunnerSite writes the site record that admission would accept now. It works while the controller is off, changes
// nothing and approves nothing: the operator puts the commitment into the approvals file. es is the decrypted provider.
func (h *Handler) DraftRunnerSite(ctx context.Context, images *templateupdates.Service, approvals RunnerApprovals, es *externalservice.ExternalService, req RunnerSiteRequest) RunnerSiteDraft {
	now := time.Now().UTC()
	nonce := make([]byte, 32)
	_, _ = rand.Read(nonce) // never fails
	site := runnerSiteProof{Nonce: hex.EncodeToString(nonce), Service: es.ID, ProviderGeneration: es.ObservationGeneration,
		PoolLimit: req.PoolLimit, SiteLimit: req.SiteLimit, MaxCreating: req.MaxCreating, AllowedOrganizations: req.Organizations,
		Network: RunnerNetworkSettings{CIDR: req.CIDR, Gateway: req.Gateway, Resolver: req.Resolver, Deny: strings.Join(req.Deny, ",")}}
	var networks []runnerGateProof // the optional cases of the project network modes
	cases := slices.DeleteFunc(slices.Clone(req.Cases), func(g runnerGateProof) bool {
		optional := knownNetworkGates([]runnerGateProof{g})
		if optional {
			networks = append(networks, g)
		}
		return optional
	})
	d := RunnerSiteDraft{Problems: append(append([]RunnerSiteProblem{}, site.settingsProblems()...), runnerGateProblems(cases, now)...)}
	add := func(check, format string, a ...any) {
		p := RunnerSiteProblem{check, fmt.Sprintf(format, a...)}
		if !slices.Contains(d.Problems, p) { // a cluster-wide one comes with every node
			d.Problems = append(d.Problems, p)
		}
	}
	for _, g := range networks {
		if why := g.problem(now); why != "" {
			add("case", "%s: %s", g.ID, why)
		}
	}
	if !knownNetworkGates(networks) {
		add("case", "a case of a project network is listed twice")
	}
	manifest := approvals.ImageDigest
	if manifest == "" {
		add("image", "no runner image is approved: write its digest as imageDigest into the file of PROXCLOUD_GITHUB_RUNNER_APPROVALS_FILE and restart the API")
	}
	if images == nil || !images.VMEnabled {
		add("image", "VM template updates are off: set PROXCLOUD_TEMPLATE_UPDATES_VM_ENABLED=true and restart the API")
	}
	ps := h.draftRunnerProvider(ctx, es, site, add)
	if ps != nil {
		h.draftRunnerNodes(ctx, ps, es, images, runnerNodeProof{Manifest: manifest, Gates: cases, NetworkGates: networks}, req, &site, add)
	}
	if len(d.Problems) > 0 {
		return d
	}
	// The same doors as after the approval: the loader of the site file, then the provider and node checks of admission.
	doc := runnerEvidenceDoc{Schema: 1, Sites: []runnerSiteProof{site}}
	commitment := runnerSiteCommitment(site)
	raw, err := json.Marshal(doc)
	if err == nil {
		_, err = readRunnerEvidence(raw, map[string]bool{commitment: true}, approvals.ImageApproved, now)
	}
	if err != nil {
		add("record", "%s", runnerRefusal(err))
		return d
	}
	g := &qualifiedRunnerSite{h: h, images: images, pin: approvals.ImageApproved}
	if _, ps, err = g.provider(ctx, site); err != nil {
		add("provider", "the provider was changed while this ran, retry: %s", runnerRefusal(err))
		return d
	}
	for _, n := range site.Nodes {
		if err := g.checkNode(ctx, ps.C, site, n, 1<<20); err != nil {
			add("node", "node %s was changed while this ran, retry: %s", n.Node, runnerRefusal(err))
		}
	}
	if len(d.Problems) == 0 {
		d.SiteFile, d.Commitment = &doc, commitment
	}
	return d
}

func runnerRefusal(err error) string {
	return strings.TrimPrefix(err.Error(), runners.ErrBlocked.Error()+": ")
}

// draftRunnerProvider makes the checks of qualifiedRunnerSite.provider one by one. nil = Proxmox cannot be asked.
func (h *Handler) draftRunnerProvider(ctx context.Context, es *externalservice.ExternalService, site runnerSiteProof, add func(check, format string, a ...any)) *pve.Service {
	if !es.IsProxmox() || es.IsDisabled() {
		add("provider", "%s is not an enabled Proxmox provider", es.ID)
		return nil
	}
	tls, guard := !es.PVEConfig().InsecureTLS, !es.PVENetworkConfig().ApplyGuardOff
	if !tls {
		add("tls", "the provider's TLS certificate is not verified: save its CA certificate or fingerprint and turn verification on")
	}
	if !guard {
		add("sdn-guard", "the provider's SDN apply guard is off: turn it on")
	}
	if tls && guard {
		ranges, err := RunnerSiteRanges(ctx, h.cloud, es, site.Network.CIDR)
		if err != nil {
			add("provider", "a pool prefix, project, zone or network of the provider uses a runner name or overlaps %s: %s", site.Network.CIDR, runnerRefusal(err))
		}
		for _, r := range ranges {
			if !pve.RunnerDeniesRanges(site.Network.Deny, []string{r}) {
				add("deny", "runners could reach the provider network %s: add it to deny", r)
			}
		}
	}
	ps, err := h.pveFor(es)
	if err != nil || ps == nil || ps.C == nil {
		add("provider", "the saved connection of this provider cannot be used: test it and save it again")
		return nil
	}
	pool, err := ps.C.GetPool(ctx, runners.VMGroup)
	if err != nil {
		add("provider", "Proxmox does not answer: %v", err)
		return nil
	}
	if pool == nil || pool.Comment != pve.RunnerPoolComment {
		add("pool", "the Proxmox pool %s is missing or is not the one the portal made: prepare the runner site first", runners.VMGroup)
	}
	return ps
}

// draftRunnerNodes reads what binds the record to the cluster, the network and each node's published template.
func (h *Handler) draftRunnerNodes(ctx context.Context, ps *pve.Service, es *externalservice.ExternalService, images *templateupdates.Service, common runnerNodeProof, req RunnerSiteRequest, site *runnerSiteProof, add func(check, format string, a ...any)) {
	if err := ps.C.RunnerClusterReady(ctx, req.Nodes...); errors.Is(err, pve.ErrRunnerVMIdentity) {
		add("nodes", "a named node is not in this cluster, a node of the cluster is offline or it has no quorum")
		return
	} else if err != nil {
		add("provider", "the cluster status could not be read: %v", err)
		return
	}
	rows, err := ps.C.ClusterResources(ctx, "vm")
	if err != nil {
		add("provider", "the VMs could not be read: %v", err)
		return
	}
	caps, err := ps.C.DetectStorage(ctx)
	if err != nil {
		add("provider", "the stores could not be read: %v", err)
		return
	}
	for _, node := range slices.Compact(slices.Sorted(slices.Values(req.Nodes))) {
		cluster := ps.C.ClusterCAFingerprint(ctx, node)
		if cluster == "" || site.Cluster != "" && cluster != site.Cluster {
			add("nodes", "the cluster certificate of node %s could not be read", node)
			continue
		}
		site.Cluster = cluster
		digest, err := ps.C.RunnerTopologyEvidence(ctx, node, req.CIDR, req.Gateway, site.Network.Deny)
		if errors.Is(err, pve.ErrRunnerVMIdentity) {
			add("network", "Proxmox gave no complete answer about the runner network and the firewall")
		} else if err != nil {
			add("network", "%v", err)
		}
		site.NetworkDigest = digest
		n := common
		n.Node = node
		if n.ManagerVersion, err = ps.C.RunnerManagerVersion(ctx, node); err != nil {
			add("nodes", "the Proxmox version of node %s could not be read", node)
		}
		if images == nil || !images.VMEnabled || n.Manifest == "" { // named above
			continue
		}
		t, ok := pve.RunnerTemplate(rows, node)
		if !ok {
			add("image", "node %s has no published runner image: import the approved one there on System > Template updates, run its smoke test and publish it", node)
			continue
		}
		cfg, err := ps.C.GetVMConfig(ctx, node, t.VMID)
		if err != nil {
			add("image", "the runner template %d on node %s could not be read: %v", t.VMID, node, err)
			continue
		}
		n.Template, n.Version, n.ConfigDigest = t.VMID, t.Version, cfg.Str("digest")
		n.Store, _, _ = strings.Cut(cfg.Str("scsi0"), ":")
		store := caps[n.Store]
		n.StorageKind = store.Type
		if _, ok := runnerStorageHeadroom(store.Nodes[node].Total, es.PVEStorageHeadroomPct()); !ok {
			add("store", "store %s on node %s has no size, or the provider keeps less than 1 %% of its stores free (storageHeadroomPct)", n.Store, node)
		}
		if !pve.RunnerLinkedStore(store, node) {
			add("store", "store %s of the runner template on node %s is not an active local LVM-thin or ZFS store for disk images: import the image to such a store", n.Store, node)
		} else if ps.C.RunnerSource(ctx, node, t.VMID, t.Version, n.Store, t.DiskGb) != nil {
			add("image", "the runner template %d on node %s was changed after its import: withdraw it and import the image again", t.VMID, node)
		}
		smoke, err := images.Smokes.Latest(ctx, es.ID, node, t.VMID, n.Manifest)
		if err != nil {
			add("image", "the smoke tests could not be read from the portal database, retry")
			continue
		}
		if smoke != nil {
			n.SmokeConfigDigest = smoke.TemplateConfigDigest
		}
		if images.VerifyRunnerImage(ctx, templateupdates.RunnerImageEvidence{Service: es.ID, Node: node, Store: n.Store, Manifest: n.Manifest, Version: n.Version, SmokeConfigDigest: n.SmokeConfigDigest, ConfigDigest: n.ConfigDigest, Template: t.VMID}, cfg) != nil {
			add("image", "the newest published runner template on node %s, %d, is not a clean import of the approved image with a passed smoke test, or that image was withdrawn: import, test and publish the approved image there", node, t.VMID)
		}
		site.Nodes = append(site.Nodes, n)
	}
}
