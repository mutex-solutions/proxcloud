package pve

import "context"

// UploadSpace is the room pveproxy has on the API node's root disk for a spooled upload
// (exported for internal/templateupdates, which streams published VM artifacts to the import store).
func (c *Client) UploadSpace(ctx context.Context) (StorageNodeState, error) {
	return c.uploadSpace(ctx)
}

// DiskSizeBytes reads the size= of one disk config value ("local-zfs:vm-1-disk-0,size=20G") in bytes
// (exported for the template update smoke test).
func DiskSizeBytes(raw string) (int64, bool) { return diskSizeBytes(raw) }
