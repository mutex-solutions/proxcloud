package kamajik8s

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"reflect"
	"strconv"
	"strings"
)

// VaultClaimRequest is set by the installation journal. The caller cannot
// choose a name, namespace, storage source, node or initial volume.
type VaultClaimRequest struct {
	InstallationID, Operation, NamespaceUID string
	SizeGiB                                 int
	HA                                      bool // one of three voters
	Member                                  int  // ordinal of the voter
	Slot                                    int  // the chart's dataSlot; 0 is the first disk
}

// Name is the claim that the chart's StatefulSet mounts for this voter and slot.
// Each restore gets the next slot.
func (r VaultClaimRequest) Name() string {
	data, set := "raft", "bao-"+r.InstallationID
	if r.HA {
		data += "-" + set + "-ha"
	}
	if r.Slot > 0 {
		data += "-r" + strconv.Itoa(r.Slot)
	}
	if r.Member > 0 {
		set += "-peer-" + strconv.Itoa(r.Member)
	}
	return data + "-" + set + "-" + strconv.Itoa(r.Member)
}

// Labels are those that the chart selects this voter by.
func (r VaultClaimRequest) Labels() map[string]any {
	if r.HA {
		return map[string]any{"app": "proxcloud-vault-ha", "installation": r.InstallationID, "member": strconv.Itoa(r.Member)}
	}
	return map[string]any{"app": "proxcloud-vault", "installation": r.InstallationID}
}

func (r VaultClaimRequest) valid() bool {
	return storeClaimInstallation.MatchString(r.InstallationID) && storeClaimUUID(r.Operation) && storeClaimUUID(r.NamespaceUID) &&
		r.Operation != r.NamespaceUID && r.SizeGiB >= 16 && r.SizeGiB <= 4096 &&
		r.Slot >= 0 && r.Member >= 0 && (r.Member == 0 || r.HA && r.Member < 3)
}

func (r VaultClaimRequest) object() map[string]any {
	return map[string]any{"apiVersion": "v1", "kind": "PersistentVolumeClaim", "metadata": map[string]any{
		"name": r.Name(), "namespace": "vault",
		"labels":      r.Labels(),
		"annotations": map[string]any{"helm.sh/resource-policy": "keep", "argocd.argoproj.io/sync-options": "Prune=false", "proxcloud.io/vault-operation": r.Operation, "proxcloud.io/namespace-uid": r.NamespaceUID},
	}, "spec": storeClaimSpec(strconv.Itoa(r.SizeGiB) + "Gi")}
}

// ConfirmPending compares the *admitted* claim, including the stock PVC
// protection finalizer. Never accept a selector, pre-bound volume, clone,
// owner, selected-node or added admission annotation as a new empty claim.
func (r VaultClaimRequest) ConfirmPending(obj map[string]any) (StoreClaimCreated, error) {
	refuse := func() (StoreClaimCreated, error) { return StoreClaimCreated{}, ErrStoreClaimUnconfirmed }
	if !r.valid() || len(obj) != 5 || obj["apiVersion"] != "v1" || obj["kind"] != "PersistentVolumeClaim" || !reflect.DeepEqual(obj["status"], map[string]any{"phase": "Pending"}) {
		return refuse()
	}
	m, _ := obj["metadata"].(map[string]any)
	want := r.object()["metadata"].(map[string]any)
	for k, v := range want {
		if !reflect.DeepEqual(m[k], v) {
			return refuse()
		}
	}
	for k := range m {
		switch k {
		case "name", "namespace", "uid", "resourceVersion", "creationTimestamp", "managedFields", "labels", "annotations", "finalizers":
		default:
			return refuse()
		}
	}
	if f, ok := m["finalizers"]; ok && !reflect.DeepEqual(f, []any{"kubernetes.io/pvc-protection"}) {
		return refuse()
	}
	uid, rv := strValue(m["uid"]), strValue(m["resourceVersion"])
	if !storeClaimUUID(uid) || uid == r.Operation || uid == r.NamespaceUID || rv == "" || len(rv) > 1024 || strings.ContainsAny(rv, "\r\n\x00") {
		return refuse()
	}
	if !reflect.DeepEqual(obj["spec"], storeClaimSpec(strconv.Itoa(r.SizeGiB)+"Gi")) && (r.SizeGiB%1024 != 0 || !reflect.DeepEqual(obj["spec"], storeClaimSpec(strconv.Itoa(r.SizeGiB/1024)+"Ti"))) {
		return refuse()
	}
	return StoreClaimCreated{UID: uid, ResourceVersion: rv}, nil
}

// CreateVaultClaim returns only the original, confirmed 201. Never substitutes
// a GET after a conflict or ambiguous POST. Contains no seal, key or Pod.
func (c *Client) CreateVaultClaim(ctx context.Context, r VaultClaimRequest) (StoreClaimCreated, error) {
	if ctx == nil || !r.valid() {
		return StoreClaimCreated{}, errStoreClaimRequest
	}
	endpoint, err := c.storeClaimURL("vault")
	if err != nil {
		return StoreClaimCreated{}, err
	}
	body, err := json.Marshal(r.object())
	if err != nil {
		return StoreClaimCreated{}, errStoreClaimRequest
	}
	raw, err := c.postCreated(ctx, endpoint, body, storeClaimResponseBytes)
	if err != nil {
		return StoreClaimCreated{}, err
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	v, ok := storeClaimValue(d, 0)
	obj, _ := v.(map[string]any)
	if _, err := d.Token(); err != io.EOF || !ok || ctx.Err() != nil {
		return StoreClaimCreated{}, ErrStoreClaimUnconfirmed
	}
	return r.ConfirmPending(obj)
}
