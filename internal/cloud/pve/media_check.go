package pve

import (
	"context"
	"fmt"
	"net/url"
	"path"
	"slices"
	"strings"

	"github.com/google/uuid"
	"golang.org/x/mod/semver"
)

// MediaBuild is the exact output of the node-local version endpoint. A patch
// or build suffix is significant: qualification must not persist across upgrades.
type MediaBuild struct {
	Version string `json:"version"`
	Release string `json:"release"`
	RepoID  string `json:"repoid"`
}

// mediaQualifiedBuilds contains only builds that have passed S6, not all PVE
// builds supported by the portal.
var mediaQualifiedBuilds = map[MediaBuild]bool{
	{Version: "9.3.1", Release: "9.3", RepoID: "4cbab754a7da645d"}: true,
}

// mediaPackages attach a CD raw and read-only, and refuse disk images at the
// upload. The build above names pve-manager only, so an older one of these can
// be installed beside it. These are the versions S6 passed with.
var mediaPackages = []struct{ name, least string }{{"qemu-server", "9.2.24"}, {"libpve-storage-perl", "9.1.26"}}

// mediaPackageProblem needs Sys.Audit on the node, as the portal's grant on
// /nodes has it. What is no plain version counts as too old.
func (c *Client) mediaPackageProblem(ctx context.Context, node string) string {
	installed, err := c.installedPackages(ctx, node)
	if err != nil {
		return "could not read the package versions of the node (needs Sys.Audit on /nodes)"
	}
	for _, p := range mediaPackages {
		if semver.Compare("v"+installed[p.name], "v"+p.least) < 0 {
			return fmt.Sprintf("customer ISOs need %s %s or newer on the node", p.name, p.least)
		}
	}
	return ""
}

type MediaNodeCheck struct {
	Node          string
	Build         MediaBuild
	Problem       string
	StoreInactive bool
}

// MediaNodes checks all online nodes individually. Offline and unreachable nodes
// are reported and never count as qualified.
func (c *Client) MediaNodes(ctx context.Context, store string) ([]MediaNodeCheck, error) {
	return c.mediaNodes(ctx, store, mediaQualifiedBuilds)
}

func (c *Client) mediaNodes(ctx context.Context, store string, qualified map[MediaBuild]bool) ([]MediaNodeCheck, error) {
	nodes, err := c.Nodes(ctx)
	if err != nil {
		return nil, err
	}
	var out []MediaNodeCheck
	for _, n := range nodes {
		r := MediaNodeCheck{Node: n.Node, Problem: "node is not online"}
		if n.Node != "" && n.Status == "online" {
			versionErr := c.get(ctx, "/nodes/"+url.PathEscape(n.Node)+"/version", nil, &r.Build)
			stores, storeErr := c.NodeStorages(ctx, n.Node)
			switch {
			case versionErr != nil || r.Build.Version == "" || r.Build.Release == "" || r.Build.RepoID == "":
				r.Problem = "could not read exact Proxmox build"
			case !qualified[r.Build]:
				r.Problem = fmt.Sprintf("Proxmox build %s (%s) has no S6 qualification", r.Build.Version, r.Build.RepoID)
			case storeErr != nil || stores == nil:
				r.Problem = "could not read storage on the node"
			case !mediaStoreActive(stores, store):
				r.Problem = "customer ISO storage is not active and enabled on the node"
				r.StoreInactive = true
			default:
				r.Problem = c.mediaPackageProblem(ctx, n.Node)
			}
		}
		out = append(out, r)
	}
	return out, nil
}

func mediaStoreActive(stores []NodeStorage, store string) bool {
	return slices.ContainsFunc(stores, func(s NodeStorage) bool {
		return s.Storage == store && s.Active == 1 && s.Enabled == 1 && slices.Contains(strings.Split(s.Content, ","), "iso")
	})
}

// MediaInventory lists every ISO file of the store. The store is on one node or
// shared, so any online node that reaches it sees all of its files.
func (c *Client) MediaInventory(ctx context.Context, store string) ([]StorageContent, error) {
	nodes, err := c.AllNodes(ctx)
	if err != nil {
		return nil, err
	}
	for _, n := range nodes {
		if n.Node == "" || n.Status != "online" {
			continue
		}
		if stores, err := c.NodeStorages(ctx, n.Node); err != nil || !mediaStoreActive(stores, store) {
			continue
		}
		if files, err := c.StorageContents(ctx, n.Node, store, "iso", 0); err == nil && files != nil {
			return files, nil
		}
	}
	return nil, fmt.Errorf("no online node could list storage %s", store)
}

type mediaStorageDef struct {
	StorageDef
	Path   string `json:"path"`
	Export string `json:"export"`
	FSName string `json:"fs-name"`
	Subdir string `json:"subdir"`
}

// MediaStoreProblem checks the storage identity, rejecting an ID which reuses
// the mount path of another visible store, including a child or a parent.
func (c *Client) MediaStoreProblem(ctx context.Context, store string) string {
	var defs []mediaStorageDef
	if err := c.get(ctx, "/storage", nil, &defs); err != nil {
		return "could not read the Proxmox storage definitions"
	}
	return mediaStoreProblem(defs, store)
}

func mediaStoreProblem(defs []mediaStorageDef, store string) string {
	for _, d := range defs {
		if d.Storage != store {
			continue
		}
		p := path.Clean(d.Path)
		if d.Disable != 0 || d.Content != "iso" || !path.IsAbs(p) || p == "/" {
			return "customer media needs an enabled ISO-only storage with its own absolute directory"
		}
		switch d.Type {
		case "dir":
			if d.Shared != 0 || d.Nodes == "" || strings.Contains(d.Nodes, ",") {
				return "a directory media store must be restricted to exactly one node and not marked shared"
			}
		case "nfs", "cephfs":
			if d.Shared != 1 {
				return "an NFS or CephFS media store must be shared"
			}
		default:
			return "customer media needs directory, NFS or CephFS storage"
		}
		for _, other := range defs {
			q := path.Clean(other.Path)
			if other.Storage != store && path.IsAbs(q) && (q == "/" || p == q || strings.HasPrefix(p, q+"/") || strings.HasPrefix(q, p+"/")) {
				return "customer media directory overlaps storage " + other.Storage
			}
			if other.Storage != store && sameRemoteMediaBacking(d, other) {
				return "customer media reuses the backing directory of storage " + other.Storage
			}
		}
		return ""
	}
	return "customer ISO storage was not found"
}

func sameRemoteMediaBacking(a, b mediaStorageDef) bool {
	if a.Type != b.Type {
		return false
	}
	switch a.Type {
	case "nfs":
		return a.Server == b.Server && path.Clean(a.Export) == path.Clean(b.Export)
	case "cephfs":
		return a.Monhost == b.Monhost && a.FSName == b.FSName && path.Clean("/"+a.Subdir) == path.Clean("/"+b.Subdir)
	}
	return false
}

// MediaStorePrivileges tests the actual effective grants, including a grant
// written with propagate=0. A seed inventory or Kubernetes token is checked
// using its own caller identity, not the portal's view of a token ACL row.
// The seed inventory proves its view by reading every storage ACL path, this
// store included (proveSeedVisibility), so its token may hold audit rights here.
func (c *Client) MediaStorePrivileges(ctx context.Context, store string, kube, seed *Client) error {
	p := "/storage/" + store
	missing, err := c.MissingPrivileges(ctx, []PrivCheck{{Path: p, Privs: bootISOPrivs}})
	if err != nil || len(missing) != 0 {
		return fmt.Errorf("verify PVEDatastoreAdmin for the portal on %s (upload, list and delete)", p)
	}
	if kube == nil {
		return fmt.Errorf("cannot prove the Kubernetes token is fenced from %s: save the secret of %s for this check", p, CAPITokenID)
	}
	if perms, err := kube.seedPermissions(ctx, p); err != nil || len(perms) != 0 {
		return fmt.Errorf("could not prove the Kubernetes token has no privileges on %s", p)
	}
	if seed == nil {
		return nil
	}
	perms, err := seed.seedPermissions(ctx, p)
	if err != nil {
		return fmt.Errorf("could not read the privileges of the seed inventory token on %s", p)
	}
	for priv := range perms {
		if !strings.HasSuffix(priv, ".Audit") {
			return fmt.Errorf("the seed inventory token holds %s on %s; it may only hold audit rights there", priv, p)
		}
	}
	return nil
}

// ProbeMediaStore writes only a synthetic, uniquely named ISO. Never remove the
// file after an unknown copy outcome: an operator can inspect the named file.
func (c *Client) ProbeMediaStore(ctx context.Context, node, store string) error {
	filename := "pc-media-check-" + uuid.NewString() + ".iso"
	data, err := BuildSeedISO(nil)
	if err != nil {
		return err
	}
	up, err := c.UploadISO(ctx, node, store, filename, data)
	if err != nil {
		return fmt.Errorf("upload probe %s: %w", filename, err)
	}
	if err := c.WaitTask(ctx, up); err != nil {
		return fmt.Errorf("upload probe %s: %w", filename, err)
	}
	files, err := c.StorageContents(ctx, node, store, "iso", 0)
	if err != nil || !slices.ContainsFunc(files, func(f StorageContent) bool {
		return f.VolID == store+":iso/"+filename && f.Size == int64(len(data))
	}) {
		return fmt.Errorf("could not verify the size of probe %s", filename)
	}
	if err := c.DeleteStorageVolume(ctx, node, store, "iso/"+filename); err != nil {
		return fmt.Errorf("delete probe %s: %w", filename, err)
	}
	files, err = c.StorageContents(ctx, node, store, "iso", 0)
	if err != nil || files == nil || slices.ContainsFunc(files, func(f StorageContent) bool { return f.VolID == store+":iso/"+filename }) {
		return fmt.Errorf("could not confirm deletion of probe %s", filename)
	}
	return nil
}
