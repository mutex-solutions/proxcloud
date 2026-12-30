package runners

import (
	"context"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
)

// Candidate is the provider's observation of a node and the runner template's
// actual root store. The scheduler supplies Effective separately. No target
// storage or alternative copy on another node may be substituted at clone time.
type Candidate struct {
	Node          string
	Images        []pve.ClusterResource
	RootStore     pve.StorageCapability
	HeadroomBytes int64
	MaxCreating   int
}

type Placement struct {
	ServiceID  string `json:"serviceId"`
	Node       string `json:"node"`
	TemplateID int    `json:"templateId"`
	Version    string `json:"version"`
	Storage    string `json:"storage"`
	DiskGiB    int    `json:"diskGb"`
}

func (c Candidate) place(p Pool, held []VM) (Placement, error) {
	image, ok := pve.RunnerTemplate(c.Images, c.Node)
	store := c.RootStore
	node := store.Nodes[c.Node]
	if !ok || image.DiskGb > p.Size.DiskGiB || !store.LinkedClone || store.Shared || !store.HasContent("images") || store.Storage == "" || (store.Type != "lvmthin" && store.Type != "zfspool") || !node.Active || c.HeadroomBytes < 0 || node.Avail < c.HeadroomBytes || c.MaxCreating < 1 {
		return Placement{}, ErrBlocked
	}
	available := (node.Avail - c.HeadroomBytes) >> 30
	creating := 0
	for _, v := range held {
		r := v.Placement
		if v.State == Gone || r.ServiceID != p.ServiceID || r.Node != c.Node {
			continue
		}
		if v.State == Starting {
			creating++
		}
		if r.Storage == store.Storage {
			if r.DiskGiB <= 0 || int64(r.DiskGiB) > available {
				return Placement{}, ErrBlocked
			}
			available -= int64(r.DiskGiB)
		}
	}
	if creating >= c.MaxCreating || int64(p.Size.DiskGiB) > available {
		return Placement{}, ErrBlocked
	}
	return Placement{ServiceID: p.ServiceID, Node: c.Node, TemplateID: image.VMID, Version: image.Version, Storage: store.Storage, DiskGiB: p.Size.DiskGiB}, nil
}

func (s *Store) TemplateHeld(ctx context.Context, service, node string, template int) (bool, error) {
	n, err := s.vms.Count(ctx, pgdoc.M{"placement.serviceId": service, "placement.node": node, "placement.templateId": template, "state": pgdoc.M{"$ne": Gone}})
	return n > 0, err
}

// CloneOptions produces only the linked clone step, never boot or a tenant
// server. The worker must re-read the image/store and pool before each attempt.
func (v VM) CloneOptions(p Pool, current Candidate) (pve.CloneOpts, error) {
	r, err := current.place(p, nil)
	if err != nil || r != v.Placement || p.State != Active || p.ID != v.PoolID || v.State != Starting || v.VMID != 0 || !pve.IsBuildName(v.BuildName) {
		return pve.CloneOpts{}, ErrBlocked
	}
	return pve.CloneOpts{Name: v.BuildName, Pool: VMGroup, Target: r.Node, Full: false}, nil
}

// JobIO reports logical VM bytes only. Reset counters, missing samples and a
// guest reboot are unknown rather than a misleading zero or negative delta.
type JobIO struct {
	ReadBytes    int64 `json:"readBytes"`
	WrittenBytes int64 `json:"writtenBytes"`
}

func DiskDelta(start, end pve.VMStatus) *JobIO {
	if start.DiskRead == nil || start.DiskWrite == nil || end.DiskRead == nil || end.DiskWrite == nil || *start.DiskRead < 0 || *start.DiskWrite < 0 || *end.DiskRead < *start.DiskRead || *end.DiskWrite < *start.DiskWrite || end.Uptime < start.Uptime {
		return nil
	}
	return &JobIO{ReadBytes: *end.DiskRead - *start.DiskRead, WrittenBytes: *end.DiskWrite - *start.DiskWrite}
}
