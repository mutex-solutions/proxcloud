package runners

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5/pgconn"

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
	VCPUs      int    `json:"vcpus"`
	RAMMiB     int    `json:"ramMb"`
}

// Check is the admission preflight. ReserveOne checks again with all holds.
func (c Candidate) Check(p Pool) error {
	_, err := c.place(p, nil)
	return err
}

// CheckWithHolds lets placement try another already qualified node when this
// store or its create concurrency is reserved. ReserveOne repeats the check
// under the site's durable cap lock.
func (c Candidate) CheckWithHolds(p Pool, held []VM) error {
	_, err := c.place(p, held)
	return err
}

func (c Candidate) identity(p Pool) (Placement, error) {
	image, ok := pve.RunnerTemplate(c.Images, c.Node)
	store := c.RootStore
	if !ok || image.DiskGb > p.Size.DiskGiB || store.Storage == "" || !pve.RunnerLinkedStore(store, c.Node) {
		return Placement{}, ErrBlocked
	}
	return Placement{ServiceID: p.ServiceID, Node: c.Node, TemplateID: image.VMID, Version: image.Version, Storage: store.Storage,
		DiskGiB: p.Size.DiskGiB, VCPUs: p.Size.VCPUs, RAMMiB: p.Size.RAMMiB}, nil
}

func (c Candidate) place(p Pool, held []VM) (Placement, error) {
	placement, err := c.identity(p)
	store := c.RootStore
	node := store.Nodes[c.Node]
	if err != nil || c.HeadroomBytes < 0 || c.MaxCreating < 1 {
		return Placement{}, ErrBlocked
	}
	full := Short(ShortStorage, "free space on the runner store", nil)
	if node.Avail < c.HeadroomBytes {
		return Placement{}, full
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
				return Placement{}, full
			}
			available -= int64(r.DiskGiB)
		}
	}
	if int64(p.Size.DiskGiB) > available {
		return Placement{}, full
	}
	if creating >= c.MaxCreating {
		return Placement{}, ErrBlocked
	}
	return placement, nil
}

// Pending adds only the difference between the reservation and the matching
// clone. A reused VMID, foreign pool or offline node is not such a match.
func (v VM) Pending(listed map[int]pve.ClusterResource) (pve.ClusterResource, bool) {
	r := v.Placement
	vm := pve.ClusterResource{Type: "qemu", Node: r.Node, Pool: VMGroup, MaxCPU: float64(r.VCPUs), MaxMem: int64(r.RAMMiB) << 20}
	if v.State == Gone {
		return vm, false
	}
	if actual, ok := listed[v.VMID]; ok && v.VMID > 0 && actual.Pool == VMGroup && actual.Node == r.Node && !actual.NodeDown &&
		((v.BuildName != "" && actual.Name == v.BuildName) || (v.UUID != "" && v.RunnerName != "" && actual.Name == v.RunnerName)) {
		vm.MaxCPU = max(0, vm.MaxCPU-actual.MaxCPU)
		vm.MaxMem = max(0, vm.MaxMem-actual.MaxMem)
	}
	return vm, vm.MaxCPU > 0 || vm.MaxMem > 0
}

// ErrNoLedger says that the table of the runner slots does not exist: which slots there were is not known.
var ErrNoLedger = errors.New("the runner reservations table does not exist")

// TemplateHeld reports whether a slot that is not GONE names the template. It reads in a transaction, where a missing
// table is an error: outside one the store would create it, and an incomplete restore would read as no slots.
func (s *Store) TemplateHeld(ctx context.Context, service, node string, template int) (bool, error) {
	var n int64
	err := s.db.WithTx(ctx, func(tc context.Context) (err error) {
		n, err = s.vms.Count(tc, pgdoc.M{"placement.serviceId": service, "placement.node": node, "placement.templateId": template, "state": pgdoc.M{"$ne": Gone}})
		return err
	})
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.Code == "42P01" { // undefined_table
		return false, ErrNoLedger
	}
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
