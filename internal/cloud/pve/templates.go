package pve

import (
	"context"
	"sort"
	"strings"
)

// Template discovery (plan IMG-V3): the image pipeline publishes a template by tagging it, and the
// portal reads the catalog from the cluster instead of hand-edited config. Only pool TemplatePool
// counts: a tag alone is no ownership proof, the pool is.
const (
	TemplatePool     = "pc-templates"
	TagTemplatePub   = "pc-public"
	TagRunnerImage   = "pc-runner-image"
	RunnerImageSlug  = "ubuntu-2404-runner"
	TagTemplateImage = "pc-img-" // pc-img-<slug>: the catalog entry the template belongs to
	// TagTemplateVersion is pc-v-<UTC yyyymmddhhmm>; fixed width, so the newest sorts last.
	TagTemplateVersion = "pc-v-"
	// TagTemplateWithdrawn marks a template whose artifact an admin withdrew (docs/template-updates.md,
	// lifecycle): it never enters the catalog again, even if pc-public is put back by hand.
	TagTemplateWithdrawn = "pc-tu-withdrawn"
)

// TemplateCopy is one cluster template of a catalog entry.
type TemplateCopy struct {
	VMID    int
	Version string // "" for a template tagged without a version (ranks oldest)
	DiskGb  int
}

// DiscoveredTemplate is one catalog entry found in the cluster. A clone to local storage must run
// on the template's own node (PVE refuses to clone to non-shared storage elsewhere), so a site with
// local VM disks publishes a copy per node.
type DiscoveredTemplate struct {
	Slug string
	// Node and VMID are the newest copy overall; ties go to the first node by name.
	Node string
	VMID int
	// Copies is the newest copy on each node.
	Copies map[string]TemplateCopy
}

// DiscoverTemplates groups the qemu rows of /cluster/resources into catalog entries, sorted by slug.
func DiscoverTemplates(rows []ClusterResource) []DiscoveredTemplate {
	bySlug := map[string]*DiscoveredTemplate{}
	for _, r := range rows {
		if r.Template != 1 || r.NodeDown || r.Pool != TemplatePool || !hasTag(r.Tags, TagTemplatePub) || hasTag(r.Tags, TagTemplateWithdrawn) {
			continue
		}
		slug := TagValue(r.Tags, TagTemplateImage)
		if slug == "" || slug == RunnerImageSlug || hasTag(r.Tags, TagRunnerImage) {
			continue
		}
		d := bySlug[slug]
		if d == nil {
			d = &DiscoveredTemplate{Slug: slug, Copies: map[string]TemplateCopy{}}
			bySlug[slug] = d
		}
		c := TemplateCopy{VMID: r.VMID, Version: TagValue(r.Tags, TagTemplateVersion), DiskGb: int((r.MaxDisk + 1<<30 - 1) >> 30)}
		if cur, ok := d.Copies[r.Node]; !ok || c.Version > cur.Version || (c.Version == cur.Version && c.VMID > cur.VMID) {
			d.Copies[r.Node] = c
		}
	}
	out := make([]DiscoveredTemplate, 0, len(bySlug))
	for _, d := range bySlug {
		nodes := make([]string, 0, len(d.Copies))
		for n := range d.Copies {
			nodes = append(nodes, n)
		}
		sort.Strings(nodes)
		best := ""
		for _, n := range nodes {
			if c := d.Copies[n]; d.Node == "" || c.Version > best {
				d.Node, d.VMID, best = n, c.VMID, c.Version
			}
		}
		out = append(out, *d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Slug < out[j].Slug })
	return out
}

// RunnerTemplate is the single resolver for placement and the last check
// before cloning. An accidentally public or withdrawn runner image is unusable
// on both paths. A copy on another node cannot serve a local linked clone.
func RunnerTemplate(rows []ClusterResource, node string) (TemplateCopy, bool) {
	var best TemplateCopy
	for _, r := range rows {
		if node == "" || r.Node != node || r.Type != "qemu" || r.Pool != TemplatePool || r.NodeDown || r.Template != 1 || r.Lock != "" || r.VMID <= 0 || r.MaxDisk <= 0 ||
			!hasTag(r.Tags, TagRunnerImage) || hasTag(r.Tags, TagTemplatePub) || hasTag(r.Tags, TagTemplateWithdrawn) || TagValue(r.Tags, TagTemplateImage) != RunnerImageSlug {
			continue
		}
		version := TagValue(r.Tags, TagTemplateVersion)
		if len(version) != 12 || strings.Trim(version, "0123456789") != "" {
			continue
		}
		if version > best.Version || version == best.Version && r.VMID > best.VMID {
			best = TemplateCopy{VMID: r.VMID, Version: version, DiskGb: int((r.MaxDisk-1)>>30) + 1}
		}
	}
	return best, best.VMID != 0
}

// Templates reads the tagged template catalog from the cluster.
func (c *Client) Templates(ctx context.Context) ([]DiscoveredTemplate, error) {
	rows, err := c.ClusterResources(ctx, "vm")
	if err != nil {
		return nil, err
	}
	return DiscoverTemplates(rows), nil
}

func hasTag(tags, want string) bool {
	for _, t := range strings.Split(tags, ";") {
		if t == want {
			return true
		}
	}
	return false
}
