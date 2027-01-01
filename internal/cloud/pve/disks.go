package pve

import (
	"context"
	"errors"
	"net/url"
	"strings"
)

// NodeDisk is a disk reported by Proxmox. A missing serial is not proof of an empty disk.
type NodeDisk struct {
	DevPath string `json:"devpath"`
	Serial  string `json:"serial"`
	WWN     string `json:"wwn"`
	Size    int64  `json:"size"`
}

// NodeDisks reads local disks with Sys.Audit on / or /nodes/{node}, without SMART probes.
func (c *Client) NodeDisks(ctx context.Context, node string) ([]NodeDisk, error) {
	var disks []NodeDisk
	if err := c.get(ctx, "/nodes/"+url.PathEscape(node)+"/disks/list", url.Values{"skipsmart": {"1"}}, &disks); err != nil {
		return nil, err
	}
	if disks == nil {
		return nil, errors.New("Proxmox returned no disk list")
	}
	for i := range disks {
		disks[i].Serial = strings.TrimSpace(disks[i].Serial)
		if strings.EqualFold(disks[i].Serial, "unknown") {
			disks[i].Serial = ""
		}
	}
	return disks, nil
}
