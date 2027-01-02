package pve

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/mutex-solutions/proxcloud/internal/cloud/media"
)

// LockMediaRecovery takes the upload serializer, not admission: the checking
// row being recovered is itself a veto on new uploads. Never POST under it.
func (s *Service) LockMediaRecovery(ctx context.Context) (context.Context, func(), error) {
	return s.takeImportUpload(ctx)
}

// imgcopy runs on the API entry node, not necessarily the storage node.
// An endpoint can fail over or load-balance, so journal every possible entry.
func (c *Client) MediaTaskNodes(ctx context.Context, target string) (string, error) {
	return c.mediaTaskNodes(ctx, target, false)
}

func (c *Client) mediaTaskNodes(ctx context.Context, target string, requireOnline bool) (string, error) {
	nodes, err := c.AllNodes(ctx)
	if err != nil {
		return "", err
	}
	names, err := mediaTaskNodeNames(nodes, requireOnline)
	if err != nil {
		return "", err
	}
	if !slices.Contains(names, target) {
		return "", fmt.Errorf("missing ISO destination node")
	}
	return strings.Join(names, ","), nil
}

func mediaTaskNodeNames(nodes []Node, requireOnline bool) ([]string, error) {
	var names []string
	for _, n := range nodes {
		if !observationID(n.Node) || strings.Contains(n.Node, ",") || slices.Contains(names, n.Node) || requireOnline && n.Status != "online" {
			return nil, fmt.Errorf("invalid ISO task node inventory")
		}
		names = append(names, n.Node)
	}
	slices.Sort(names)
	return names, nil
}

// MediaCopyStopped checks the authenticated upload reply, following the
// worker named in the UPID even for a remote destination.
func (c *Client) MediaCopyStopped(ctx context.Context, up UPID) (bool, error) {
	if err := seedUploadTaskID(up); err != nil {
		return false, err
	}
	st, err := c.TaskStatus(ctx, up)
	if err != nil || st.Status != "stopped" || st.ExitStatus == "" || st.Type != "" && st.Type != "imgcopy" ||
		st.UPID != "" && st.UPID != string(up) || st.Node != "" && st.Node != up.Node() {
		return false, fmt.Errorf("unverified ISO copy task")
	}
	return TaskOK(st.ExitStatus), nil
}

// MediaCopiesIdle is only for a manager resolving a lost UPID. The active
// list avoids a time cutoff (including clock skew and rotated task history).
// Without a task ID any active imgcopy may be the writer, even after token
// rotation. A filtered, full or unreadable page cannot establish absence.
func (c *Client) MediaCopiesIdle(ctx context.Context, target, original string) bool {
	nodes, err := c.mediaTaskNodes(ctx, target, true)
	if err != nil || original != "" && original != nodes {
		return false
	}
	authority, err := c.nodeAuthority(ctx)
	if err != nil || authority != nodes || !c.mediaCopiesIdle(ctx, nodes) {
		return false
	}
	after, err := c.nodeAuthority(ctx)
	return err == nil && after == nodes
}

func (c *Client) mediaCopiesIdle(ctx context.Context, nodes string) bool {
	const limit = 500
	for _, node := range strings.Split(nodes, ",") {
		tasks, err := c.nodeTasks(ctx, node, formVals{"source": "active", "typefilter": "imgcopy", "limit": itoa(limit)})
		if err != nil || tasks == nil || len(tasks) >= limit {
			return false
		}
		for _, task := range tasks {
			up := UPID(task.UPID)
			if task.Node != node || up.Node() != node || task.Type != "imgcopy" || task.User == "" || task.StartTime <= 0 {
				return false
			}
			if _, err := c.MediaCopyStopped(ctx, up); err != nil {
				return false
			}
		}
	}
	return true
}

// MediaUploadRoom conservatively assumes a directory store shares /var/tmp's
// disk. When the operator supplies a remote store its free space is read too.
func (c *Client) MediaUploadRoom(ctx context.Context, node, storage string, size int64, headroom float64) error {
	spool, err := c.UploadSpace(ctx)
	if err != nil {
		return err
	}
	stores, err := c.NodeStorages(ctx, node)
	if err != nil {
		return err
	}
	for _, s := range stores {
		if s.Storage == storage && s.Active == 1 && s.Enabled == 1 {
			need := size
			if s.Type == "dir" {
				if size > math.MaxInt64/2 {
					return fmt.Errorf("not enough room for the media upload")
				}
				need = size * 2
			}
			if StorageHasRoom(spool, need, headroom) && StorageHasRoom(StorageNodeState{Active: true, Total: s.Total, Avail: s.Avail}, need, headroom) {
				return nil
			}
			return fmt.Errorf("the ISO store or API node has insufficient room for the upload")
		}
	}
	return fmt.Errorf("the customer ISO store is not active")
}

// UploadMedia sends a staged ISO in a length-delimited multipart request.
// Callers must persist the attempt name before dispatch; any absent/invalid task
// response has an unknown outcome, including a transport timeout.
func (c *Client) UploadMedia(ctx context.Context, node, storage, filename string, src io.Reader, size int64) (UPID, error) {
	if size <= 0 || !strings.HasPrefix(filename, "pc-") || !strings.HasSuffix(filename, ".iso") {
		return "", fmt.Errorf("invalid media upload data")
	}
	up, err := c.uploadSizedFile(ctx, node, storage, filename, "iso", src, size, "", "")
	if err != nil {
		return "", err
	}
	if err := seedUploadTaskID(up); err != nil {
		return "", err
	}
	return up, nil
}

// Proxmox may put a total beside data. A short page is not a complete
// inventory, even when its data is an otherwise valid empty array.
func completeList[T any](ctx context.Context, c *Client, path string, query url.Values) ([]T, error) {
	var answer wholeAnswer
	if err := c.get(ctx, path, query, &answer); err != nil {
		return nil, err
	}
	var rows []T
	if err := json.Unmarshal(answer["data"], &rows); err != nil || rows == nil {
		return nil, fmt.Errorf("missing Proxmox inventory")
	}
	if raw, ok := answer["total"]; ok {
		n, err := strconv.Atoi(strings.Trim(string(raw), `"`))
		if err != nil || n != len(rows) {
			return nil, fmt.Errorf("incomplete Proxmox inventory")
		}
	}
	return rows, nil
}

// MediaFile returns nil only for an authoritative successful list from that node
// that did not contain this exact filename. A null/incomplete reply is unknown.
func (c *Client) MediaFile(ctx context.Context, node, storage, name string) (*StorageContent, error) {
	rows, err := completeList[StorageContent](ctx, c, storageContentPath(node, storage), url.Values{"content": {"iso"}})
	if err != nil {
		return nil, err
	}
	volume := storage + ":iso/" + name
	var item *StorageContent
	for i := range rows {
		if !strings.HasPrefix(rows[i].VolID, storage+":iso/") || rows[i].VolID == storage+":iso/" || rows[i].Content != "iso" {
			return nil, fmt.Errorf("Proxmox returned an incomplete ISO inventory")
		}
		if rows[i].VolID == volume {
			if item != nil || rows[i].Size <= 0 || rows[i].CTime <= 0 {
				return nil, fmt.Errorf("Proxmox returned an invalid ISO inventory entry")
			}
			item = &rows[i]
		}
	}
	if item == nil {
		// A filtered listing or inactive mount cannot prove absence.
		if err := c.vmInventoryPermission(ctx, "/storage/"+storage, "Datastore.Audit", false); err != nil {
			return nil, err
		}
		stores, err := c.NodeStorages(ctx, node)
		if err != nil || !slices.ContainsFunc(stores, func(s NodeStorage) bool {
			return s.Storage == storage && s.Active == 1 && s.Enabled == 1 && slices.Contains(strings.Split(s.Content, ","), "iso")
		}) {
			return nil, fmt.Errorf("ISO storage is not active")
		}
	}
	return item, nil
}

// MediaHeldError names the guest that keeps an ISO from being removed or released, for the operator: it can be a server
// of another project, so a customer never reads it.
type MediaHeldError struct {
	VMID   int
	Node   string
	Reason string
}

func (e *MediaHeldError) Error() string {
	return fmt.Sprintf("guest %d on node %s %s", e.VMID, e.Node, e.Reason)
}

// MediaUnreferenced is nil when no guest refers to an ISO. Claims exclude concurrent portal attaches. Also veto any
// reference in the provider's visible current or pending configs, including operator edits.
//
// An ISO of a project is only ever attached to servers of that project, so what cannot be known of another project's
// server does not hold it: neither an unreadable config (its node is down) nor a lock. In the project's own pool a lock
// does, as a clone or a rollback at work can bring a reference back, unless it leaves the config as it is
// (lockKeepsConfig). A lock that came or went since the list does too. An empty projectID is an ISO of the catalog,
// which every project can attach: there each guest counts.
func (s *Service) MediaUnreferenced(ctx context.Context, projectID, name string) error {
	var guests []ClusterResource
	if err := s.C.seedRead(ctx, "/cluster/resources", url.Values{"type": {"vm"}}, &guests); err != nil {
		return err
	}
	s.C.markNodeDown(ctx, guests)
	for _, vm := range guests {
		if vm.Node == "" || vm.VMID <= 0 || (vm.Type != "qemu" && vm.Type != "lxc") {
			return fmt.Errorf("cannot verify guest references")
		}
		held := func(reason string) error { return &MediaHeldError{VMID: vm.VMID, Node: vm.Node, Reason: reason} }
		own := projectID == "" || vm.Pool == s.PoolFor(projectID)
		foreign := !own && s.PoolPrefix != "" && strings.HasPrefix(vm.Pool, s.PoolPrefix)
		if foreign && vm.NodeDown {
			continue // each read would wait for the dead node, and a node has many guests
		}
		base := fmt.Sprintf("/nodes/%s/%s/%d", url.PathEscape(vm.Node), vm.Type, vm.VMID)
		var current VMConfig
		var pending []map[string]any
		err := s.C.seedRead(ctx, base+"/config", url.Values{"current": {"1"}}, &current)
		if err == nil && len(current) == 0 {
			err = errors.New("empty config")
		}
		if err == nil {
			err = s.C.seedRead(ctx, base+"/pending", nil, &pending)
		}
		lock := current.Str("lock")
		switch {
		case seedMentions(map[string]any(current), name) || seedMentions(pending, name):
			return held("has the ISO in its config")
		case ctx.Err() != nil:
			return ctx.Err()
		case err != nil && !foreign:
			return held("has a config that cannot be read; bring its node back, or remove the node from the cluster if it is lost")
		case own && (lock != vm.Lock || lock != "" && !lockKeepsConfig(lock)):
			return held(fmt.Sprintf("is locked (%s); if no task is at work on it, clear the lock (qm unlock %d)", cmp.Or(lock, vm.Lock), vm.VMID))
		}
	}
	return nil
}

// MediaBacking pins file operations to the storage definition seen on push.
// Repointing an ID or reusing it for another mount never authorizes a delete.
func (c *Client) MediaBacking(ctx context.Context, node, storage string) (string, error) {
	return c.seedBacking(ctx, node, storage)
}

// SameMediaBacking reports whether the storage still has the definition that MediaBacking recorded on push.
func (c *Client) SameMediaBacking(ctx context.Context, node, storage, recorded string) (bool, error) {
	_, same, err := c.sameBacking(ctx, node, storage, recorded)
	return same, err
}

// CanWriteOffMediaCopy checks storage loss and writer inactivity on the original cluster.
// A node missing from the verified membership cannot still write there; an offline member can.
func (c *Client) CanWriteOffMediaCopy(ctx context.Context, cluster string, a media.Attempt) bool {
	members, err := c.nodeAuthority(ctx)
	if err != nil || cluster == "" {
		return false
	}
	nodes, err := completeList[Node](ctx, c, "/nodes", nil)
	if err != nil {
		return false
	}
	current, err := mediaTaskNodeNames(nodes, false)
	if err != nil || strings.Join(current, ",") != members {
		return false
	}
	up := UPID(a.UPID)
	worker := up.Node()
	if up != "" && (seedUploadTaskID(up) != nil || a.TaskNodes != "" && !slices.Contains(strings.Split(a.TaskNodes, ","), worker)) {
		return false
	}
	var fingerprint string
	for _, n := range nodes {
		if n.Status != "online" {
			if up == "" || n.Node == a.Node || n.Node == worker {
				return false
			}
			continue
		}
		if fingerprint == "" {
			fingerprint = c.MediaClusterKey(ctx, n.Node)
		}
	}
	if fingerprint != cluster || !c.mediaBackingGone(ctx, a, slices.Contains(current, a.Node)) {
		return false
	}
	if up == "" {
		// Include newly joined nodes too: without a UPID there is no known worker.
		if !c.mediaCopiesIdle(ctx, members) {
			return false
		}
	} else if slices.Contains(current, worker) {
		if _, err := c.MediaCopyStopped(ctx, up); err != nil {
			return false
		}
	}
	after, err := c.nodeAuthority(ctx)
	return err == nil && after == members
}

func (c *Client) mediaBackingGone(ctx context.Context, a media.Attempt, targetPresent bool) bool {
	if targetPresent {
		if same, err := c.SameMediaBacking(ctx, a.Node, a.Storage, a.Backing); err == nil {
			return !same
		}
	}
	// When the destination is gone, require the definition to be removed. GET /storage/<id>
	// requires Datastore.Allocate, so use the list with the audit right that makes the store visible.
	if c.seedPermission(ctx, "/storage/"+a.Storage, "Datastore.Audit", false) != nil {
		return false
	}
	defs, err := completeList[StorageDef](ctx, c, "/storage", nil)
	return err == nil && !slices.ContainsFunc(defs, func(d StorageDef) bool { return d.Storage == "" || d.Storage == a.Storage })
}

// MediaClusterKey identifies the cluster across provider credential rotation.
// A missing CA fingerprint is not a usable identity for a later delete.
func (c *Client) MediaClusterKey(ctx context.Context, node string) string {
	return c.ClusterCAFingerprint(ctx, node)
}
