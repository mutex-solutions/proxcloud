package pve

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

// StorageDef is one row of GET /storage — the cluster-level storage definition.
type StorageDef struct {
	Storage string `json:"storage"`
	Type    string `json:"type"`    // "zfspool" | "lvmthin" | "rbd" | "nfs" | "dir" | ...
	Content string `json:"content"` // comma-separated: "images,rootdir,iso,..."
	Nodes   string `json:"nodes"`   // comma-separated node restriction; "" = all nodes
	Shared  int    `json:"shared"`
	Disable int    `json:"disable"`
	Sparse  int    `json:"sparse"`  // zfspool / zfs: thin-provisioned zvols
	Server  string `json:"server"`  // nfs / cifs / glusterfs: the file server's address
	Monhost string `json:"monhost"` // rbd / cephfs on an external Ceph: its monitors; empty = the nodes' own Ceph
	Portal  string `json:"portal"`  // iscsi / iscsidirect: the target's address
}

// storageLists are the list values of a definition, in the order json.Marshal writes their keys. Proxmox joins each from
// the keys of a hash, so every answer has them in another order.
var storageLists = []string{"content", "content-dirs", "nodes"}

// sortList brings a list value of a Proxmox answer into one order.
func sortList(s string) string {
	l := splitList(s)
	slices.Sort(l)
	return strings.Join(l, ",")
}

// sortStorageLists brings a definition into the one form in which two reads of it can be compared.
func sortStorageLists(def map[string]any) {
	for _, k := range storageLists {
		if s, ok := def[k].(string); ok {
			def[k] = sortList(s)
		}
	}
}

func storageFingerprint(def map[string]any) (string, error) {
	raw, err := json.Marshal(def)
	if err != nil {
		return "", err
	}
	h := sha256.Sum256(raw)
	return hex.EncodeToString(h[:]), nil
}

// maxStorageOrders is the most orders madeInAnotherOrder tries: the seven content types of Proxmox with five nodes.
const maxStorageOrders = 5040 * 120

// madeInAnotherOrder reports whether stored is the fingerprint of def with its lists in some other order: until v0.20.0
// a fingerprint was made from the order of one answer. Only the order may differ, never a value.
func madeInAnotherOrder(def map[string]any, stored string) bool {
	const mark = "\x00" // no value of storage.cfg has it
	want, err := hex.DecodeString(stored)
	if err != nil || len(want) != sha256.Size {
		return false
	}
	marked, lists, orders := maps.Clone(def), [][]string{}, 1
	for _, k := range storageLists {
		s, ok := def[k].(string)
		if !ok {
			continue
		}
		l := splitList(s)
		for i := range l {
			if orders *= i + 1; orders > maxStorageOrders {
				return false
			}
			q, _ := json.Marshal(l[i])
			l[i] = string(q[1 : len(q)-1])
		}
		marked[k], lists = mark, append(lists, l)
	}
	raw, err := json.Marshal(marked)
	if err != nil {
		return false
	}
	text := strings.Split(string(raw), `\u0000`)
	if len(text) != len(lists)+1 {
		return false
	}
	// try extends the JSON text in buf with the entries of list n from at on, in every order, and then with the rest.
	var try func(buf []byte, n, at int) bool
	try = func(buf []byte, n, at int) bool {
		if n == len(lists) {
			h := sha256.Sum256(buf)
			return bytes.Equal(h[:], want)
		}
		l := lists[n]
		if at == len(l) {
			return try(append(buf, text[n+1]...), n+1, 0)
		}
		if at > 0 {
			buf = append(buf, ',')
		}
		for i := at; i < len(l); i++ {
			l[at], l[i] = l[i], l[at]
			if try(append(buf, l[at]...), n, at+1) {
				return true
			}
			l[at], l[i] = l[i], l[at]
		}
		return false
	}
	return try([]byte(text[0]), 0, 0)
}

// ListStorage lists cluster storage definitions (validates admin storage-profile config).
func (c *Client) ListStorage(ctx context.Context) ([]StorageDef, error) {
	var out []StorageDef
	if err := c.get(ctx, "/storage", nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// NodeStorage is one row of GET /nodes/{node}/storage — live status + capacity.
type NodeStorage struct {
	Storage string `json:"storage"`
	Type    string `json:"type"`
	Content string `json:"content"`
	Active  int    `json:"active"`
	Enabled int    `json:"enabled"`
	Shared  int    `json:"shared"`
	Total   int64  `json:"total"`
	Used    int64  `json:"used"`
	Avail   int64  `json:"avail"`
}

// NodeStorages lists storage visible on one node (scheduler capacity input).
func (c *Client) NodeStorages(ctx context.Context, node string) ([]NodeStorage, error) {
	var out []NodeStorage
	if err := c.get(ctx, "/nodes/"+node+"/storage", nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// looseInt reads an integer that Proxmox sends as a number or as a string; null and "" are 0. Only ctime uses it, so
// its error names that field.
type looseInt int64

func (n *looseInt) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `"`)
	if s == "" || s == "null" {
		*n = 0
		return nil
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return fmt.Errorf("ctime: %s is not an integer", b)
	}
	*n = looseInt(v)
	return nil
}

// StorageContent is one volume/ISO/template on a storage.
type StorageContent struct {
	SHA256  string   `json:"sha256,omitempty"` // only when the store reports a digest
	VolID   string   `json:"volid"`            // "local-zfs:vm-101-disk-0"
	Content string   `json:"content"`
	Format  string   `json:"format"`
	Size    int64    `json:"size"`
	Used    int64    `json:"used"`
	VMID    int      `json:"vmid"`
	Parent  string   `json:"parent"` // a linked clone's base volume ("base-9200-disk-0@__base__", a backing file path)
	CTime   looseInt `json:"ctime"`  // backups: when it was taken; a string on LVM and LVM-thin
	Notes   string   `json:"notes"`  // backups: vzdump's notes-template, rendered
}

func storageContentPath(node, storage string) string {
	return "/nodes/" + node + "/storage/" + url.PathEscape(storage) + "/content"
}

// StorageContents lists a storage's content, optionally filtered by content type
// ("images", "iso", "vztmpl", ...) and owning vmid.
func (c *Client) StorageContents(ctx context.Context, node, storage, content string, vmid int) ([]StorageContent, error) {
	form := formVals{"content": content, "vmid": itoa(vmid)}.values()
	var out []StorageContent
	if err := c.get(ctx, storageContentPath(node, storage), form, &out); err != nil {
		return nil, err
	}
	return out, nil
}
