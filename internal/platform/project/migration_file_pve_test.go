package project

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestFileServerInputs(t *testing.T) {
	keys := fnTestKeys(t)
	const link = "https://example.invalid/disk?temporary=private"
	d := serverDisk{Format: "qcow2", URL: link, Checksum: strings.Repeat("b", 64)}
	request := map[string]any{"disks": []serverDisk{d, {Format: "vmdk", UploadBytes: 5}}}
	data := map[string]any{"name": "moved", "flavorId": "small", "networkInterfaces": []any{map[string]any{"uuid": "lan"}}, "import": request}
	data["networkMbps"] = 9000 // a customer cannot set this or put it in a job
	m := Migration{ID: "one", ProjectID: "p", ServiceID: "here"}
	payload, err := m.planFiles(keys, data)
	if err != nil || m.State != "uploading" || m.Target.Start != nil || m.Firmware != "bios" || m.Target.NetworkID != "lan" || m.Customer.Files[0].algorithm() != "sha256" {
		t.Fatal(err)
	}
	stored, err := json.Marshal(m)
	if err != nil || bytes.Contains(stored, []byte("private")) || bytes.Contains(payload, []byte("private")) {
		t.Fatal("unsealed link")
	}
	if bytes.Contains(stored, []byte("networkMbps")) || bytes.Contains(payload, []byte("networkMbps")) {
		t.Fatal("stored a customer-supplied speed")
	}
	if got, err := m.linkedDisk(keys, payload, 0); err != nil || got != link {
		t.Fatal("link did not round trip", err)
	}
	for _, other := range []Migration{{ID: "one", ProjectID: "p", ServiceID: "there"}, {ID: "one", ProjectID: "q", ServiceID: "here"}, {ID: "two", ProjectID: "p", ServiceID: "here"}} {
		if _, err := other.linkedDisk(keys, payload, 0); err == nil {
			t.Fatal("link accepted for another migration")
		}
	}
	if _, err := m.planFiles(nil, data); err == nil {
		t.Fatal("accepted a link without a key")
	}
	for _, bad := range []any{nil, []any{}, []serverDisk{{Format: "raw", UploadBytes: 4}}, []serverDisk{{Format: "vmdk", URL: link, UploadBytes: 4}}, []serverDisk{{Format: "qcow2", UploadBytes: 200<<30 + 1}}, []serverDisk{{Format: "qcow2", URL: "file:///disk"}}, []serverDisk{{Format: "vmdk", URL: link, Checksum: "incorrect"}}, []map[string]any{{"source": "files:import/another.vmdk", "format": "vmdk", "uploadBytes": 4}}} {
		request["disks"] = bad
		if _, err := m.planFiles(keys, data); err == nil {
			t.Fatal("invalid disk accepted")
		}
	}
	maxDisks := make([]serverDisk, 16)
	for i := range maxDisks {
		maxDisks[i] = serverDisk{Format: "vmdk", UploadBytes: 200 << 30}
	}
	request["disks"] = maxDisks
	if _, err := m.planFiles(nil, data); err != nil {
		t.Fatal(err)
	}
	request["disks"] = append(maxDisks, d)
	if _, err := m.planFiles(keys, data); err == nil {
		t.Fatal("accepted more than 16 disks")
	}
	request["disks"] = []serverDisk{d}
	for _, key := range []string{"imageId", "networkIds", "storage", "projectId", "serverId", "keyName", "userData", "securityGroupNames", "securityGroupIds", "node", "publicNetworkId"} {
		data[key] = "other"
		if _, err := m.planFiles(keys, data); err == nil {
			t.Fatal("accepted", key)
		}
		delete(data, key)
	}
}
