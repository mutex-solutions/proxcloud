package pve

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/url"
	"slices"
	"strconv"
	"strings"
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
	nodes, err := c.Nodes(ctx)
	if err != nil {
		return "", err
	}
	var names []string
	for _, n := range nodes {
		if !observationID(n.Node) || strings.Contains(n.Node, ",") || slices.Contains(names, n.Node) || requireOnline && n.Status != "online" {
			return "", fmt.Errorf("invalid ISO task node inventory")
		}
		names = append(names, n.Node)
	}
	if !slices.Contains(names, target) {
		return "", fmt.Errorf("missing ISO destination node")
	}
	slices.Sort(names)
	return strings.Join(names, ","), nil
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
	if err != nil || authority != nodes {
		return false
	}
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
	after, err := c.nodeAuthority(ctx)
	return err == nil && after == nodes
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

// Claims exclude concurrent portal attaches. Also veto any reference in the
// provider's visible current or pending configs, including operator edits.
func (c *Client) MediaUnreferenced(ctx context.Context, name string) error {
	var guests []ClusterResource
	if err := c.seedRead(ctx, "/cluster/resources", url.Values{"type": {"vm"}}, &guests); err != nil {
		return err
	}
	for _, vm := range guests {
		if vm.Node == "" || vm.VMID <= 0 || vm.Lock != "" || (vm.Type != "qemu" && vm.Type != "lxc") {
			return fmt.Errorf("cannot verify guest references")
		}
		base := fmt.Sprintf("/nodes/%s/%s/%d", url.PathEscape(vm.Node), vm.Type, vm.VMID)
		var current map[string]any
		if err := c.seedRead(ctx, base+"/config", url.Values{"current": {"1"}}, &current); err != nil || len(current) == 0 || current["lock"] != nil || seedMentions(current, name) {
			return fmt.Errorf("cannot exclude a current media reference")
		}
		var pending []map[string]any
		if err := c.seedRead(ctx, base+"/pending", nil, &pending); err != nil || seedMentions(pending, name) {
			return fmt.Errorf("cannot exclude a pending media reference")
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

// MediaClusterKey identifies the cluster across provider credential rotation.
// A missing CA fingerprint is not a usable identity for a later delete.
func (c *Client) MediaClusterKey(ctx context.Context, node string) string {
	return c.ClusterCAFingerprint(ctx, node)
}
