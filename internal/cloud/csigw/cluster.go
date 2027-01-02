package csigw

// cluster.go is the gateway's side of a cluster's life: the controller config minted at create, and the release after
// a delete that revokes the credential and removes the disks the cluster still has.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// ControllerVMID is the plugin's default features.controllerVmID: every disk a cluster creates is vm-9999-pvc-….
const ControllerVMID = pve.CSIControllerVMID

// Endpoint is the gateway as the clusters' controllers reach it: its URL (https://host:port) and the PEM CA its
// certificate is checked against.
type Endpoint struct {
	URL string
	CA  string
	// CertFile is the listener's certificate, empty where this replica does not serve the gateway. It is a path and not
	// an answer: the file is renewed in place (cert-manager, a mounted Secret), so Off reads it each time.
	CertFile string
}

// ControllerSecret mints the cluster's credential and returns the data of the Secret its proxmox-csi controller mounts
// at /etc/proxmox: config.yaml, pointing at the gateway with the cluster's token, and the CA it trusts. The secret
// exists only in this answer.
func (s *Store) ControllerSecret(ctx context.Context, c Credential, ep Endpoint) (map[string]string, error) {
	if ep.URL == "" || ep.CA == "" {
		return nil, errors.New("csigw: the gateway needs a URL and a CA")
	}
	c.ControllerVMID = ControllerVMID
	tokenID, secret, err := s.MintCredential(ctx, c)
	if err != nil {
		return nil, err
	}
	cfg, err := json.Marshal(map[string]any{
		"features": map[string]any{"provider": "capmox", "controllerVmID": c.ControllerVMID},
		"clusters": []any{map[string]any{
			"url":          strings.TrimRight(ep.URL, "/") + "/api2/json",
			"ca_file":      "/etc/proxmox/ca.crt",
			"token_id":     tokenID,
			"token_secret": secret,
			"region":       c.Region,
		}},
	})
	if err != nil {
		return nil, err
	}
	// JSON is YAML.
	return map[string]string{"config.yaml": string(cfg), "ca.crt": ep.CA}, nil
}

// ReleaseCluster runs once a deleted cluster's workers are gone: it revokes the credential, then deletes every disk the
// registry holds for the cluster and marks its row deleted. gw builds the gateway's client of a compute provider, portal the
// portal's own (census.removed).
// A provider that no longer exists has nothing left to delete on. Any other error leaves the remaining rows,
// so the caller's sweep runs it again: a disk a running VM uses may answer in-use until it does not. Which VM a disk is
// attached to is not asked, so one attached by hand to another VM goes too. A disk still being created (creatingGrace)
// and not on its store yet is such an error: it may show up later, and only its row says whose it is.
// A PersistentVolume with the Retain policy goes too: with the cluster gone, nothing can mount it again.
func (s *Store) ReleaseCluster(ctx context.Context, clusterID string, gw, portal func(context.Context, string) (*pve.Client, error)) error {
	if err := s.RevokeCredential(ctx, clusterID); err != nil {
		return err
	}
	for range 5 { // a few: with the credential revoked, only calls and syncs on their way still change a row
		if again, err := s.releaseVolumes(ctx, clusterID, gw, portal); err != nil {
			return err
		} else if !again {
			// Nobody can poll the cluster's tasks any more.
			_, err = s.tasks.DeleteMany(ctx, pgdoc.M{"clusterId": clusterID})
			return err
		}
	}
	return errors.New("csigw: the cluster's volumes keep changing")
}

// releaseVolumes is one pass over the cluster's rows. again: a row was no longer as this pass read it, so what the pass
// knows of the stores may be another row's, and the rows are to be read anew. The closed rows come last: an earlier
// release may have closed one whose disk is there (Store.reopen), and that disk goes as well.
func (s *Store) releaseVolumes(ctx context.Context, clusterID string, gw, portal func(context.Context, string) (*pve.Client, error)) (again bool, err error) {
	var rows, closed []Volume
	if err := s.vols.Find(ctx, pgdoc.M{"clusterId": clusterID, "state": pgdoc.M{"$ne": StateDeleted}}, &rows); err != nil {
		return false, err
	}
	if err := s.vols.Find(ctx, pgdoc.M{"clusterId": clusterID, "state": StateDeleted}, &closed); err != nil {
		return false, err
	}
	stores := map[string]*census{} // nil: the provider is gone
	for _, v := range append(rows, closed...) {
		c, ok := stores[v.ComputeServiceID]
		if !ok {
			cl, err := gw(ctx, v.ComputeServiceID)
			switch {
			case err == nil:
				c = newCensus(cl)
				c.portal = func(ctx context.Context) (*pve.Client, error) { return portal(ctx, v.ComputeServiceID) }
			case errors.Is(err, externalservice.ErrNotFound), v.State == StateDeleted && errors.Is(err, ErrNoGatewayToken):
			default:
				return false, err
			}
			stores[v.ComputeServiceID] = c
		}
		same, err := s.releaseVolume(ctx, c, v)
		if err != nil {
			return false, fmt.Errorf("csigw: delete %s: %w", v.VolID, err)
		}
		again = again || !same
	}
	return again, nil
}

// releaseVolume deletes v's disk when its store still lists it (census.find), through a node that lists it, and closes
// the row. Asking first keeps "already gone" from being read off an error message. The disk is matched by
// Volume.isDisk: a creating row on a file store holds "<s>:<name>" while PVE lists "<s>:9999/<name>", and the delete
// takes the listed one. Before the delete the row turns deleting, if it is still as v was read: a sync drops an expired creating row, and
// then the name, with the disk under it, can be another cluster's. A deleting row is never dropped. The log names the
// disk before each try, so an operator can tell later what went. A disk that went with its node or store (errLost) has
// nothing left to delete: its row closes. same: the row was as read at each write.
func (s *Store) releaseVolume(ctx context.Context, c *census, v Volume) (same bool, err error) {
	closed := v.State == StateDeleted
	if c != nil {
		d, node, err := c.find(ctx, &v)
		lost := errors.Is(err, errLost)
		switch {
		case closed && errors.Is(err, errNoPlace):
			return true, nil
		case err != nil && !lost:
			return false, err
		case node == "" && v.young(time.Now()):
			return false, errors.New("its create may still be running")
		case lost:
			v.logLost()
		case node != "":
			to := v
			to.State, to.DeletedAt = StateDeleting, nil
			if closed { // it bills from now until it is gone, as in Store.reopen
				now := time.Now().UTC()
				to.CreatedAt = &now
			}
			if same, err := s.SwapVolume(ctx, &v, &to); err != nil || !same {
				return same, err
			}
			v, closed = to, false
			_, name, _ := strings.Cut(d.VolID, ":")
			slog.Info("csi gateway: deleting a disk of a deleted cluster", "cluster", v.ClusterID, "project", v.ProjectID, "volume", d.VolID)
			if err := c.cl.DeleteStorageVolume(ctx, node, v.Storage, name); err != nil {
				return false, err
			}
		}
	}
	if closed {
		return true, nil
	}
	to, now := v, time.Now().UTC()
	to.State, to.DeletedAt = StateDeleted, &now
	return s.SwapVolume(ctx, &v, &to)
}

// logLost names a volume whose row closes because its disk went with its node or store.
func (v *Volume) logLost() {
	slog.Warn("csi gateway: the node or the store of a volume was removed from Proxmox, the volume is closed as lost",
		"cluster", v.ClusterID, "project", v.ProjectID, "volume", v.VolID, "node", v.Node)
}

// listedDisk is a disk as its store lists it.
type listedDisk struct {
	VolID string
	Size  int64
}

// storeList is what one node says of a store. With err set the node proves nothing.
type storeList struct {
	disks  map[string][]listedDisk // by name (diskBase): a file store may hold one name under several "<vmid>/"
	shared bool
	err    error
}

// disk is the one of the listed disks that is v's (Volume.isDisk).
func (l storeList) disk(v *Volume) (listedDisk, bool) {
	same := l.disks[diskBase(v.VolID)]
	if i := slices.IndexFunc(same, func(d listedDisk) bool { return v.isDisk(d.VolID) }); i >= 0 {
		return same[i], true
	}
	return listedDisk{}, false
}

var (
	errStoreNotOffered = errors.New("the store is not offered on the node")
	errStoreInactive   = errors.New("the store is not active on the node")
	errNodesUnknown    = errors.New("csigw: Proxmox did not list its nodes")
	errNoPlace         = errors.New("csigw: no node of the provider has the store")
	errNoRight         = errors.New("so Proxmox hides the clusters' disks from it")
	// errLost is the errNoPlace of a disk that is gone for good: the row's node left the Proxmox cluster (census.left), or the
	// provider has no store of that name. Without it the store or the node may only be away for now, and the disk is there.
	errLost = fmt.Errorf("%w, and the disk's node or store was removed from it", errNoPlace)
)

// census reads one provider's stores for one pass over the registry, each store of a node once.
type census struct {
	cl    *pve.Client
	lists map[string]storeList // by node/store
	nodes []pve.Node
	// members are the nodes of the Proxmox cluster, nil when they are not known. asked: they were read (left).
	members map[string]pve.ClusterMember
	asked   bool
	// portal builds the portal's client, to ask what the gateway's token cannot see: whether a store it has no right on still
	// exists (removed), and which nodes the Proxmox cluster has (left). nil: neither is proven.
	portal func(context.Context) (*pve.Client, error)
}

func newCensus(cl *pve.Client) *census { return &census{cl: cl, lists: map[string]storeList{}} }

func (c *census) list(ctx context.Context, node, s string) storeList {
	key := node + "/" + s
	l, ok := c.lists[key]
	if !ok {
		l = listDisks(ctx, c.cl, node, s)
		if errors.Is(l.err, errNoRight) && c.removed(ctx, s) {
			l.err = fmt.Errorf("%w: %s was removed: %w", errLost, s, l.err)
		}
		c.lists[key] = l
	}
	return l
}

// removed: the provider has no store s any more. Proxmox deletes the permissions on a store's path with the store, so a
// gateway token with a row of its own per store cannot see that itself. The portal's token can, where its right comes from
// /storage: Proxmox leaves out of the list what a token may not see, so without a right on the path the list says nothing.
func (c *census) removed(ctx context.Context, s string) bool {
	if c.portal == nil {
		return false
	}
	cl, err := c.portal(ctx)
	return err == nil && storeRemoved(ctx, cl, s)
}

// left: the Proxmox cluster has node as a member no more. A list of the nodes without it does not say so: a node that has
// just started, or whose corosync does not run, lists itself alone. It then shows no cluster in its status, or one without
// quorum. Asked once.
func (c *census) left(ctx context.Context, node string) bool {
	if !c.asked && c.portal != nil {
		c.asked = true
		if cl, err := c.portal(ctx); err == nil {
			if members, quorate, err := cl.ClusterMembers(ctx); err == nil && quorate {
				c.members = members
			}
		}
	}
	_, member := c.members[node]
	return len(c.members) > 0 && !member
}

func storeRemoved(ctx context.Context, cl *pve.Client, s string) bool {
	have, err := cl.Permissions(ctx, "/storage/"+s)
	if err != nil || !have["Datastore.Audit"] && !have["Datastore.AllocateSpace"] {
		return false
	}
	defs, err := cl.ListStorage(ctx)
	return err == nil && len(defs) > 0 && !slices.ContainsFunc(defs, func(d pve.StorageDef) bool { return d.Storage == s })
}

// find says what v's store lists of its disk and on which node; node "" means the disk is gone. One empty list does not
// prove that: Proxmox gives it without an error on a node where the volume group of a shared store is not active or a
// shared directory is not mounted. So the disk counts as gone only when the store is active on the row's node and, for a
// shared store, no other node where it is active lists the disk. When the row's node is offline, or has the store no
// more, the other nodes of a shared store decide. Only a node that Proxmox calls offline is passed over: one of unknown
// status is asked like one that is online. Everything else is an error, a list of nodes that is empty or lacks the node
// that just answered too, and the caller keeps the row. errNoPlace is the error when nothing is left to ask: the store was
// removed, or the row's node has it no more or is no node any more, and every other one is online and has no shared store
// of that name. It is errLost when the store or the node is proven to be out of the provider. A node that is missing from
// the list without that proof (left) is errNoPlace too, whatever the others say of a shared store: more may be missing.
func (c *census) find(ctx context.Context, v *Volume) (d listedDisk, node string, err error) {
	own := c.list(ctx, v.Node, v.Storage)
	if d, ok := own.disk(v); ok {
		return d, v.Node, nil
	}
	if own.err == nil && !own.shared {
		return d, "", nil
	}
	if errors.Is(own.err, errNoPlace) {
		return d, "", own.err
	}
	if c.nodes == nil {
		if c.nodes, err = c.cl.AllNodes(ctx); err != nil {
			return d, "", err
		}
	}
	away, answered := true, own.err == nil // away: the row's node has no say
	asleep := false                        // another node may have the store, but cannot say
	known := slices.ContainsFunc(c.nodes, func(n pve.Node) bool { return n.Node == v.Node })
	var failed error
	if len(c.nodes) == 0 || own.err == nil && !known {
		failed = errNodesUnknown
	}
	for _, n := range c.nodes {
		if n.Status == "offline" {
			asleep = true
			continue
		}
		if n.Node == v.Node {
			away = errors.Is(own.err, errStoreNotOffered)
			continue
		}
		l := c.list(ctx, n.Node, v.Storage)
		if d, ok := l.disk(v); ok && l.shared {
			return d, n.Node, nil
		}
		switch {
		case errors.Is(l.err, errStoreNotOffered):
		case errors.Is(l.err, errStoreInactive):
			asleep = true
		case l.err != nil:
			failed = l.err
		case l.shared: // not a local store of the same name
			answered = true
		}
	}
	left := !known && failed == nil && c.left(ctx, v.Node)
	if failed == nil && own.err != nil && (!away || !answered || !known && !left) {
		failed = own.err
		if away && !asleep && (!known || errors.Is(own.err, errStoreNotOffered)) {
			why := errNoPlace
			if left || c.removed(ctx, v.Storage) {
				why = errLost
			} else if !known {
				why = fmt.Errorf("%w, and no quorate cluster status shows that %s was removed", errNoPlace, v.Node)
			}
			failed = fmt.Errorf("%w: %w", why, own.err)
		}
	}
	return d, "", failed
}

// listDisks lists the disks store s holds on node. Proxmox leaves out what the token may not see
// instead of refusing the call, and a disk of vm-9999, which is no VM, shows only with Datastore.Allocate. The callers
// take a disk that is not listed for gone, so a token without that right gets an error here, not a short list, and so
// does a store that is not active, which Proxmox lists as empty.
func listDisks(ctx context.Context, cl *pve.Client, node, s string) storeList {
	have, err := cl.Permissions(ctx, "/storage/"+s)
	if err != nil {
		return storeList{err: err}
	}
	if !have["Datastore.Allocate"] {
		return storeList{err: fmt.Errorf("csigw: the gateway token lacks Datastore.Allocate on /storage/%s, %w", s, errNoRight)}
	}
	stores, err := cl.NodeStorages(ctx, node)
	if err != nil {
		return storeList{err: err}
	}
	if stores == nil { // no answer, unlike a list without the store
		return storeList{err: fmt.Errorf("csigw: %s gave no list of its stores", node)}
	}
	i := slices.IndexFunc(stores, func(n pve.NodeStorage) bool { return n.Storage == s })
	if i < 0 {
		return storeList{err: fmt.Errorf("csigw: %s on %s: %w", s, node, errStoreNotOffered)}
	}
	if stores[i].Active != 1 {
		return storeList{err: fmt.Errorf("csigw: %s on %s: %w", s, node, errStoreInactive)}
	}
	list, err := cl.StorageContents(ctx, node, s, "images", 0)
	if err != nil {
		return storeList{err: err}
	}
	if list == nil {
		return storeList{err: fmt.Errorf("csigw: %s gave no list of the disks on %s", node, s)}
	}
	out := storeList{disks: make(map[string][]listedDisk, len(list)), shared: stores[i].Shared == 1}
	for _, c := range list {
		name := diskBase(c.VolID)
		out.disks[name] = append(out.disks[name], listedDisk{VolID: c.VolID, Size: c.Size})
	}
	return out
}

// diskBase is a volid's disk name without the store and a file store's "<vmid>/" directory: the name in a row's id.
func diskBase(volid string) string {
	_, disk, _ := strings.Cut(volid, ":")
	return disk[strings.LastIndex(disk, "/")+1:]
}

// isDisk: volid is v's disk. A file store puts the disk of a row that holds the bare name under the controller's VM
// directory. The same name under any other directory is not the cluster's, whatever the row says: the gateway lets no
// cluster touch such a disk either (Handler.owned).
func (v *Volume) isDisk(volid string) bool {
	s, disk, _ := strings.Cut(volid, ":")
	name, ok := baseName(ControllerVMID, disk)
	return ok && (volid == v.VolID || s+":"+name == v.VolID)
}

// young: a create of the row may still be running, so a disk that is not on its store proves nothing.
func (v *Volume) young(now time.Time) bool {
	return v.State == StateCreating && (v.CreatedAt == nil || now.Sub(*v.CreatedAt) <= creatingGrace)
}
