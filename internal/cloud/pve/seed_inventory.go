package pve

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

// seedRead is deliberately GET-only. A credential's identity is never returned
// in reference evidence or a cleanup report.
func (c *Client) seedRead(ctx context.Context, p string, q url.Values, out any) error {
	raw, err := c.passGet(ctx, p, q)
	if err != nil {
		return fmt.Errorf("seed inventory request failed (%s)", p)
	}
	if len(raw) == 0 || string(raw) == "null" {
		return fmt.Errorf("seed inventory returned no data (%s)", p)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("seed inventory returned invalid data (%s)", p)
	}
	return nil
}
func privilegeFlag(v any) bool {
	switch x := v.(type) {
	case float64:
		return x == 1
	case bool:
		return x
	case int:
		return x == 1
	}
	return false
}

// PVE reports propagation, not a grant bit. A zero still grants the exact path.
func (c *Client) seedPermissions(ctx context.Context, p string) (map[string]any, error) {
	var perms map[string]map[string]any
	if err := c.seedRead(ctx, "/access/permissions", url.Values{"path": {p}}, &perms); err != nil {
		return nil, err
	}
	for _, v := range perms[p] {
		if !privilegeFlag(v) && v != false && v != float64(0) {
			return nil, fmt.Errorf("seed permissions on %s are malformed", p)
		}
	}
	return perms[p], nil
}

// seedGrantError: the token answered, and it lacks a right. A failed read is another error.
type seedGrantError struct{ path, priv string }

func (e *seedGrantError) Error() string {
	return fmt.Sprintf("cannot verify %s on %s; docs/server-seed-safety.md lists the grants of the portal token and of a separate inventory reader", e.priv, e.path)
}

func (c *Client) seedPermission(ctx context.Context, p, priv string, propagate bool) error {
	perms, err := c.seedPermissions(ctx, p)
	if err != nil {
		return err
	}
	if v, ok := perms[priv]; !ok || (propagate && !privilegeFlag(v)) {
		return &seedGrantError{p, priv}
	}
	return nil
}

// proveSeedVisibility uses /access Sys.Audit to obtain the FULL ACL tree. The
// all-effective-permissions API omits empty NoAccess shadows, so it is NOT a
// completeness proof. Every relevant ACL path is checked explicitly instead.
func (c *Client) proveSeedVisibility(ctx context.Context) (string, error) {
	for _, p := range []struct{ path, priv string }{{"/access", "Sys.Audit"}, {"/", "Sys.Audit"}, {"/nodes", "Sys.Audit"}, {"/vms", "VM.Audit"}, {"/pool", "VM.Audit"}, {"/storage", "Datastore.Audit"}} {
		if err := c.seedPermission(ctx, p.path, p.priv, p.path != "/" && p.path != "/access"); err != nil {
			return "", err
		}
	}
	var acls []ACLEntry
	if err := c.seedRead(ctx, "/access/acl", nil, &acls); err != nil {
		return "", err
	}
	paths := map[string]string{}
	for _, a := range acls {
		if a.Path == "" || a.Type == "" || a.RoleID == "" || a.UGID == "" || (a.Propagate != 0 && a.Propagate != 1) {
			return "", fmt.Errorf("seed inventory ACL tree is incomplete")
		}
		switch {
		case strings.HasPrefix(a.Path, "/vms/"), strings.HasPrefix(a.Path, "/pool/"):
			paths[a.Path] = "VM.Audit"
		case strings.HasPrefix(a.Path, "/storage/"):
			paths[a.Path] = "Datastore.Audit"
		case strings.HasPrefix(a.Path, "/nodes/"):
			paths[a.Path] = "Sys.Audit"
		}
	}
	for p, priv := range paths {
		if err := c.seedPermission(ctx, p, priv, strings.HasPrefix(p, "/pool/")); err != nil {
			return "", err
		}
	}
	// A digest detects changes during a scan without exposing usernames/ACLs.
	rows := make([]string, 0, len(acls))
	for _, a := range acls {
		rows = append(rows, fmt.Sprintf("%s|%s|%s|%s|%d", a.Path, a.Type, a.UGID, a.RoleID, a.Propagate))
	}
	slices.Sort(rows)
	h := sha256.Sum256([]byte(strings.Join(rows, "\n")))
	return hex.EncodeToString(h[:]), nil
}

// seedBacking hashes the complete physical storage definition, not just its
// friendly ID. New/unknown properties fail closed on a changed definition.
func (c *Client) seedBacking(ctx context.Context, node, store string) (string, error) {
	def, err := c.backingDefinition(ctx, node, store)
	if err != nil {
		return "", err
	}
	return storageFingerprint(def)
}

// sameBacking compares the definition with the hash recorded for a file on the store. current is today's hash of it,
// which replaces a recorded one of another order.
func (c *Client) sameBacking(ctx context.Context, node, store, recorded string) (current string, same bool, err error) {
	def, err := c.backingDefinition(ctx, node, store)
	if err != nil {
		return "", false, err
	}
	if current, err = storageFingerprint(def); err != nil {
		return "", false, err
	}
	return current, current == recorded || madeInAnotherOrder(def, recorded), nil
}

func (c *Client) backingDefinition(ctx context.Context, node, store string) (map[string]any, error) {
	// The definition comes from the GET /storage list: it shows a store to a token with Datastore.Audit on it, while
	// GET /storage/<store> needs Datastore.Allocate and answers 403 for the portal token (F51). Both carry the same
	// fields per store. The single read stays for a token the list shows nothing to.
	var def map[string]any
	var defs []map[string]any
	if err := c.seedRead(ctx, "/storage", nil, &defs); err == nil {
		for _, d := range defs {
			if d["storage"] == store {
				def = d
			}
		}
	}
	if def == nil {
		if err := c.seedRead(ctx, "/storage/"+url.PathEscape(store), nil, &def); err != nil {
			return nil, err
		}
	}
	if len(def) == 0 || def["type"] == nil {
		return nil, fmt.Errorf("seed storage identity is unavailable")
	}
	delete(def, "digest")
	delete(def, "storage")
	// Shared means the same ID is accessible on each node; local IDs name a
	// different file per node and are consequently bound to their original node.
	shared := privilegeFlag(def["shared"])
	if !shared {
		def["seedNode"] = node
	}
	sortStorageLists(def)
	return def, nil
}

// A known reason to keep this CD need not block others. Any other error
// means the inventory could not be trusted for this pass.
type seedVeto string

func (v seedVeto) Error() string { return string(v) }

const seedInUse seedVeto = "seed remains referenced by a guest or its original VM is still present"

// errSeedBusy: a guest was being changed, so this scan proves nothing. It is no evidence of a reference either: the
// first observation stands, or a site with a nightly backup would start the grace again every night.
var errSeedBusy = errors.New("seed inventory has a busy guest")

// seedNumberFree is what the portal token can prove where the documented grants hide the guests outside its pools. A
// CD's random name is only ever given to the VM the portal made it for, and what the portal clones, restores or turns
// into a template from that VM stays in the project's pool. So the token must see that pool, and no guest it cannot see
// may hold the VM's number, which Proxmox answers from the whole guest list. The scan itself covers the guests it sees.
func (c *Client) seedNumberFree(ctx context.Context, a *SeedArtifact, pool string, seen []ClusterResource) error {
	if err := c.seedPermission(ctx, "/pool/"+pool, "VM.Audit", true); err != nil {
		return err
	}
	id, err := strconv.Atoi(a.ServerID)
	if err != nil || id <= 0 {
		return seedVeto("original seed VM number is unavailable")
	}
	if slices.ContainsFunc(seen, func(r ClusterResource) bool { return r.VMID == id }) {
		return nil
	}
	free, err := c.VMIDFree(ctx, id)
	if err != nil {
		return fmt.Errorf("seed inventory cannot read whether the VM number is free")
	}
	if !free {
		return seedVeto("a guest that the portal token cannot see holds the VM number of the seed")
	}
	return nil
}

func (c *Client) seedISO(ctx context.Context, a *SeedArtifact, store string) (StorageContent, error) {
	var file StorageContent
	files, err := c.StorageContents(ctx, a.Node, store, "iso", 0)
	if err != nil || files == nil {
		return file, fmt.Errorf("seed ISO inventory unavailable")
	}
	for _, f := range files {
		if f.VolID != a.Volume {
			continue
		}
		if file.VolID != "" || f.Content != "iso" || f.Size <= 0 || f.CTime <= 0 {
			return file, fmt.Errorf("seed ISO inventory is incomplete")
		}
		file = f
		file.SHA256 = strings.ToLower(f.SHA256)
	}
	if file.VolID == "" {
		return file, seedVeto("seed ISO is not listed on its original store")
	}
	return file, nil
}

// SeedReferences returns only a veto, never VM configs or guest data. Every
// reader failure makes absence unproven. All matching basenames veto even on
// another store: conservative alias handling covers the same NFS export or
// CephFS subdirectory registered under multiple storage IDs, without DNS/SSRF.
// pool is the project's pool when c is the portal's own token: without the right to see every guest, seedNumberFree is
// the proof. A separate reader (pool "") must see them all.
func (c *Client) SeedReferences(ctx context.Context, owner *Client, a *SeedArtifact, pool string) error {
	store, name, _, _, ok := ownedSeedVolume(a.Volume)
	if !ok {
		return fmt.Errorf("invalid owned seed volume")
	}
	before, err := c.proveSeedVisibility(ctx)
	var missing *seedGrantError
	ownView := pool != "" && errors.As(err, &missing)
	if err != nil && !ownView {
		return err
	}
	cluster, err := c.seedClusterIdentity(ctx, a.Node)
	if err != nil {
		return err
	}
	writerCluster, err := owner.seedClusterIdentity(ctx, a.Node)
	if err != nil {
		return err
	}
	if cluster != a.Cluster || writerCluster != a.Cluster {
		return seedVeto("seed cluster identity changed")
	}
	// A VM can return under another number. Check its UUID across the entire site.
	original, err := uuid.Parse(a.VMUUID)
	if err != nil || original == uuid.Nil {
		return seedVeto("original seed VM identity is unavailable")
	}
	standalone := strings.HasPrefix(cluster, standaloneSeedPrefix)
	backing, same, err := c.sameBacking(ctx, a.Node, store, a.Backing)
	if err != nil {
		return err
	}
	if !same {
		return seedVeto("seed storage definition changed")
	}
	a.Backing = backing // checkSeedReferences stores it
	if a.ISOSize <= 0 || a.ISOCTime <= 0 {
		return seedVeto("original seed ISO identity is unavailable; operator inspection required")
	}
	file, err := c.seedISO(ctx, a, store)
	if err != nil {
		return err
	}
	if file.Size != a.ISOSize || int64(file.CTime) != a.ISOCTime || file.SHA256 != a.ISOSHA256 ||
		(a.NoRefsAt != nil && a.ISOCTime > a.NoRefsAt.Unix()) {
		return seedVeto("seed ISO does not match the upload; operator inspection required")
	}
	var vms []ClusterResource
	if err := c.seedRead(ctx, "/cluster/resources", url.Values{"type": {"vm"}}, &vms); err != nil {
		return err
	}
	manifest := func(v []ClusterResource) string {
		ids := []string{}
		for _, r := range v {
			ids = append(ids, fmt.Sprintf("%s:%d:%s:%s", r.Type, r.VMID, r.Node, r.Lock))
		}
		slices.Sort(ids)
		return strings.Join(ids, "|")
	}
	start := manifest(vms)
	for _, vm := range vms {
		if vm.VMID <= 0 || vm.Node == "" {
			return fmt.Errorf("seed inventory includes an unknown guest")
		}
		// A backup and a snapshot leave what this scan reads as it is, also when their task is gone and the lock stays.
		if vm.Lock != "" && !lockKeepsConfig(vm.Lock) {
			return errSeedBusy
		}
		if vm.Type != "qemu" {
			return fmt.Errorf("seed inventory cannot prove references of guest type %s", vm.Type)
		}
		if err := c.seedPermission(ctx, "/vms/"+strconv.Itoa(vm.VMID), "VM.Audit", false); err != nil {
			return err
		}
		base := qemuPath(vm.Node, vm.VMID)
		for _, q := range []url.Values{{"current": {"1"}}, {"current": {"0"}}} {
			var cfg VMConfig
			if err := c.seedRead(ctx, base+"/config", q, &cfg); err != nil {
				return err
			}
			if len(cfg) == 0 {
				return fmt.Errorf("seed inventory has an empty guest config")
			}
			if cfg.Str("lock") != vm.Lock {
				return errSeedBusy
			}
			if seedMentions(map[string]any(cfg), name) {
				return seedInUse
			}
			id, err := uuid.Parse(vmConfigUUID(cfg))
			if (standalone && vm.Node != a.Node) || err != nil || id == uuid.Nil {
				return fmt.Errorf("original seed VM is not proven gone")
			}
			if id == original {
				return seedInUse
			}
		}
		var pending []map[string]any
		if err := c.seedRead(ctx, base+"/pending", nil, &pending); err != nil {
			return err
		}
		if seedMentions(pending, name) {
			return seedInUse
		}
		var snaps []struct {
			Name string `json:"name"`
			Lock string `json:"lock"`
		}
		if err := c.seedRead(ctx, base+"/snapshot", nil, &snaps); err != nil {
			return err
		}
		for _, sn := range snaps {
			if sn.Lock != "" && !lockKeepsConfig(sn.Lock) {
				return errSeedBusy
			}
			if sn.Name == "current" {
				continue
			}
			if sn.Name == "" {
				return fmt.Errorf("seed inventory has an unnamed snapshot")
			}
			var cfg VMConfig
			if err := c.seedRead(ctx, base+"/snapshot/"+url.PathEscape(sn.Name)+"/config", nil, &cfg); err != nil {
				return err
			}
			if len(cfg) == 0 {
				return fmt.Errorf("seed inventory has an empty snapshot config")
			}
			// One that is being made or removed, or was cut off, has its whole config: it is written first and goes last.
			if lock := cfg.Str("lock"); lock != "" && !lockKeepsConfig(lock) {
				return errSeedBusy
			}
			if seedMentions(map[string]any(cfg), name) {
				return seedInUse
			}
		}
	}
	var end []ClusterResource
	if err := c.seedRead(ctx, "/cluster/resources", url.Values{"type": {"vm"}}, &end); err != nil {
		return err
	}
	if manifest(end) != start {
		return errSeedBusy
	}
	if ownView {
		return c.seedNumberFree(ctx, a, pool, end)
	}
	after, err := c.proveSeedVisibility(ctx)
	if err != nil {
		return err
	}
	if before != after {
		return fmt.Errorf("ACL tree changed during seed reference scan")
	}
	return nil
}
func seedMentions(v any, name string) bool {
	switch x := v.(type) {
	case string:
		// Scan all fields (including unused disks, custom paths and snapshots),
		// not the limited slot list used to locate our normal cloud-init drive.
		for _, part := range strings.FieldsFunc(x, func(r rune) bool { return r == ',' || r == '=' || r == ' ' || r == '\n' || r == '\t' || r == ';' }) {
			if path.Base(part) == name || strings.Contains(part, "/"+name) {
				return true
			}
		}
	case map[string]any:
		for _, it := range x {
			if seedMentions(it, name) {
				return true
			}
		}
	case []any:
		for _, it := range x {
			if seedMentions(it, name) {
				return true
			}
		}
	case []map[string]any:
		for _, it := range x {
			if seedMentions(it, name) {
				return true
			}
		}
	}
	return false
}

const standaloneSeedPrefix = "standalone-v1:"

// seedClusterIdentity pins the creation site, not a mutable URL. Keep the
// existing digest for named clusters, including clusters of one.
func (c *Client) seedClusterIdentity(ctx context.Context, node string) (string, error) {
	var rows []map[string]any
	if err := c.seedRead(ctx, "/cluster/status", nil, &rows); err != nil {
		return "", err
	}
	if len(rows) == 1 && rows[0]["type"] == "node" {
		// Standalone Proxmox has no cluster row or corosync node number.
		// A partial cluster read or an offline peer is not a standalone site.
		r := rows[0]
		ip, _ := r["ip"].(string)
		_, ipErr := netip.ParseAddr(ip)
		id, numbered := r["nodeid"]
		if !observationID(node) || r["name"] != node || !privilegeFlag(r["local"]) || !privilegeFlag(r["online"]) ||
			(numbered && id != float64(0)) || ipErr != nil {
			return "", fmt.Errorf("standalone seed node identity is incomplete")
		}
		var nodes []Node
		if err := c.seedRead(ctx, "/nodes", nil, &nodes); err != nil {
			return "", err
		}
		if len(nodes) != 1 || nodes[0].Node != node || nodes[0].Status != "online" {
			return "", fmt.Errorf("standalone seed node inventory disagrees")
		}
		root := c.ClusterCAFingerprint(ctx, node)
		if root == "" {
			return "", fmt.Errorf("standalone seed node root certificate is unavailable")
		}
		h := sha256.Sum256([]byte(node + "|" + ip + "|" + root))
		return standaloneSeedPrefix + hex.EncodeToString(h[:]), nil
	}
	identity := []string{}
	cluster := false
	for _, r := range rows {
		switch r["type"] {
		case "cluster":
			if !privilegeFlag(r["quorate"]) || r["name"] == nil {
				return "", fmt.Errorf("seed cluster is not proven quorate")
			}
			cluster = true
			identity = append(identity, fmt.Sprint(r["name"]))
		case "node":
			if r["name"] == nil || r["ip"] == nil || r["nodeid"] == nil {
				return "", fmt.Errorf("seed cluster membership identity is incomplete")
			}
			identity = append(identity, fmt.Sprintf("%v:%v:%v", r["name"], r["ip"], r["nodeid"]))
		}
	}
	if !cluster || len(identity) < 2 {
		return "", fmt.Errorf("seed cleanup requires a named quorate cluster")
	}
	slices.Sort(identity)
	h := sha256.Sum256([]byte(strings.Join(identity, "|")))
	return hex.EncodeToString(h[:]), nil
}

// GoneCandidate lets the UUID scan decide after VMID reuse, even within the
// same project. The cache can skip work, never authorize removal.
func (a SeedArtifact) GoneCandidate(row *cloud.CloudResource) bool {
	return a.Cluster != "" && a.VMUUID != "" &&
		(row == nil || !strings.EqualFold(vmRowUUID(row), a.VMUUID))
}

// SeedVMExists asks the same complete reader whether a server ID still exists.
// A missing cache row cannot authorize revoking a live seed or its rebuild data.
func (c *Client) SeedVMExists(ctx context.Context, id string) (bool, error) {
	if _, err := c.proveSeedVisibility(ctx); err != nil {
		return false, err
	}
	var rows []ClusterResource
	if err := c.seedRead(ctx, "/cluster/resources", url.Values{"type": {"vm"}}, &rows); err != nil {
		return false, err
	}
	for _, r := range rows {
		if strconv.Itoa(r.VMID) == id {
			return true, nil
		}
	}
	return false, nil
}
