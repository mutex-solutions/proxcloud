package pve

import (
	"context"
	"fmt"
	"io"
	"math"
	"net/url"
	"strings"
)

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

// MediaFile returns nil only for an authoritative successful list from that node
// that did not contain this exact filename. A null/incomplete reply is unknown.
func (c *Client) MediaFile(ctx context.Context, node, storage, name string) (*StorageContent, error) {
	rows, err := c.StorageContents(ctx, node, storage, "iso", 0)
	if err != nil {
		return nil, err
	}
	if rows == nil {
		return nil, fmt.Errorf("Proxmox returned no ISO inventory")
	}
	volume := storage + ":iso/" + name
	var item *StorageContent
	for i := range rows {
		if rows[i].VolID == "" || rows[i].Content != "iso" {
			return nil, fmt.Errorf("Proxmox returned an incomplete ISO inventory")
		}
		if rows[i].VolID == volume {
			if item != nil || rows[i].Size <= 0 || rows[i].CTime <= 0 {
				return nil, fmt.Errorf("Proxmox returned an invalid ISO inventory entry")
			}
			item = &rows[i]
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

// MediaClusterKey identifies the cluster across provider credential rotation.
// A missing CA fingerprint is not a usable identity for a later delete.
func (c *Client) MediaClusterKey(ctx context.Context, node string) string {
	return c.ClusterCAFingerprint(ctx, node)
}
