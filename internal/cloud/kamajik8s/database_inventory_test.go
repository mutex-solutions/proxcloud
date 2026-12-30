package kamajik8s

import (
	"strings"
	"testing"
)

func TestDatabaseObjectsLeft(t *testing.T) {
	const id = "pc-d-00000001"
	pods := inventoryPage("/api/v1/namespaces/tenant-z/pods", "", "", "11")
	pods.body = strings.Replace(pods.body, "PersistentVolumeClaimList", "PodList", 1)
	claims := inventoryPage(inventoryFirstPath, "", "", "22")
	pvs := inventoryPage(inventoryPVPath, "", "", "33")
	claim := strings.Replace(inventoryClaim, `"data"`, `"storage-pc-d-00000001-0"`, 1)
	pv := strings.Replace(inventoryPV, `"csi":`, `"claimRef":{"namespace":"tenant-z","name":"pc-d-00000001-1","uid":"claim-1"},"csi":`, 1)
	for _, tc := range []struct {
		name         string
		replies      []inventoryReply
		left, failed bool
	}{
		{"all gone", []inventoryReply{pods, claims, pvs}, false, false},
		{"claim", []inventoryReply{pods, inventoryPage(inventoryFirstPath, "", "", "22", claim)}, true, false},
		{"retained volume", []inventoryReply{pods, claims, inventoryPage(inventoryPVPath, "", "", "33", pv)}, true, false},
		{"other namespace", []inventoryReply{pods, claims, inventoryPage(inventoryPVPath, "", "", "33", strings.Replace(pv, "tenant-z", "tenant-a", 1))}, false, false},
		{"missing permission", []inventoryReply{pods, claims, {inventoryPVPath, "", 403, ""}}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := inventoryServer(t, tc.replies...)
			left, err := c.DatabaseObjectsLeft(t.Context(), "tenant-z", id)
			if left != tc.left || (err != nil) != tc.failed {
				t.Fatalf("left=%v err=%v", left, err)
			}
		})
	}
}
