//go:build integration

package integration

import (
	"context"
	"net/http"
	"strconv"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
)

// A volume create reads its type, its name and its availabilityZone as strings. A value of another JSON type was read
// as not sent, so the create went on with the default: another volume type, a derived name, a node the scheduler
// picked (#800). Each is refused before anything is looked up, and nothing is created. A create that sends strings, or
// leaves the fields out, is answered as before. Every case has a site of its own.
func TestVolumeCreateFieldsMustBeStrings(t *testing.T) {
	ctx := context.Background()
	notStrings := []struct{ name, json string }{
		{"a number", `7`}, {"a boolean", `true`}, {"an array", `["x"]`}, {"an object", `{"x":"y"}`}, {"null", `null`},
	}
	type site struct {
		f      *rowsPVE
		repo   *cloud.Repo
		create func(data string) (int, string)
	}
	// newSite has server 101 and the project's holder, VM 200: a volume on no server is a disk on it.
	newSite := func(t *testing.T) *site {
		t.Helper()
		f := &rowsPVE{}
		repo, _, post := rowsSite(t, f, map[int]map[string]string{
			101: {"scsi0": "local-zfs:vm-101-disk-0,size=10G"},
			200: {"tags": "pc-holder;proxcloud"},
		})
		return &site{f: f, repo: repo, create: func(data string) (int, string) {
			return post("/cloud", `{"type":"VOLUME","data":`+data+`}`)
		}}
	}
	// refused fails unless the create of data gets this answer, the project has the one volume row it had and Proxmox
	// got no write.
	refused := func(t *testing.T, data string, code int, message string) {
		t.Helper()
		s := newSite(t)
		want := `{"errors":{"code":` + strconv.Itoa(code) + `,"message":"` + message + `"}}`
		if got, body := s.create(data); got != code || body != want {
			t.Fatalf("answer = %d %s, want %d %s", got, body, code, want)
		}
		if rows, err := s.repo.FindByServiceProjectAndType(ctx, "svc", "p1", cloud.TypeVolume); err != nil || len(rows) != 1 {
			t.Fatalf("volume rows: %d, %v, want the 1 there was", len(rows), err)
		}
		if len(s.f.writes) != 0 {
			t.Fatalf("writes to Proxmox: %v, want none", s.f.writes)
		}
	}

	for _, f := range []struct{ field, message string }{
		{"type", "type must be a string"}, {"name", "name must be a string"}, {"availabilityZone", "availabilityZone must be a string"},
	} {
		for _, tt := range notStrings {
			t.Run(f.field+" is "+tt.name, func(t *testing.T) {
				refused(t, `{"sizeGiB":1,"`+f.field+`":`+tt.json+`}`, http.StatusBadRequest, f.message)
			})
		}
	}
	for _, tt := range []struct{ name, data, message string }{
		// The server is judged first, as it was before the other three were (#781).
		{"the four are numbers", `{"sizeGiB":1,"name":7,"type":7,"availabilityZone":7,"serverId":7}`, "serverId must be a string"},
		// A volume on a server takes the server's node and reads no availabilityZone: the type is wrong all the same.
		{"availabilityZone is a number, on a server", `{"sizeGiB":1,"serverId":"101","availabilityZone":7}`, "availabilityZone must be a string"},
		// The types are judged before a value is looked up.
		{"availabilityZone is a number, with a type the provider does not have", `{"sizeGiB":1,"type":"no-such-type","availabilityZone":7}`, "availabilityZone must be a string"},
		// The size is read first, as it was.
		{"type is a number, with no size", `{"type":7}`, "sizeGiB is required: a whole number of at least 1"},
		// A string that names nothing keeps its own answer.
		{"a type the provider does not have", `{"sizeGiB":1,"type":"no-such-type"}`, "Unknown volume type"},
	} {
		t.Run(tt.name, func(t *testing.T) { refused(t, tt.data, http.StatusBadRequest, tt.message) })
	}
	t.Run("an availabilityZone that is no node", func(t *testing.T) {
		refused(t, `{"sizeGiB":1,"availabilityZone":"no-such-zone"}`, http.StatusConflict, "No node has room for a 1 GB volume on this storage type")
	})

	// The create goes on: a 1 GB volume of the provider's default volume type on node pve1, on the holder (its first disk,
	// under the disk's file name unless the request names it) or on the server.
	const onHolder, onServer = "local-zfs:vm-200-disk-0", "local-zfs:vm-101-disk-1"
	for _, tt := range []struct{ name, data, volID, wantName, status string }{
		{"none of the three", `{"sizeGiB":1}`, onHolder, "vm-200-disk-0", "available"},
		{"each as an empty string", `{"sizeGiB":1,"type":"","name":"","availabilityZone":""}`, onHolder, "vm-200-disk-0", "available"},
		{"a type", `{"sizeGiB":1,"type":"standard"}`, onHolder, "vm-200-disk-0", "available"},
		{"a name", `{"sizeGiB":1,"name":"data-1"}`, onHolder, "data-1", "available"},
		{"an availabilityZone", `{"sizeGiB":1,"availabilityZone":"pve1"}`, onHolder, "vm-200-disk-0", "available"},
		{"the three, on a server", `{"sizeGiB":1,"serverId":"101","type":"standard","name":"data-1","availabilityZone":"pve1"}`, onServer, "data-1", "in-use"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := newSite(t)
			if code, body := s.create(tt.data); code != http.StatusOK {
				t.Fatalf("answer = %d %s, want 200", code, body)
			}
			row, err := s.repo.FindByServiceIDAndExternalID(ctx, "svc", tt.volID)
			if err != nil || row == nil {
				t.Fatalf("the row of the new volume %s: %+v, %v", tt.volID, row, err)
			}
			if v, _ := row.Data["volume"].(map[string]any); v["name"] != tt.wantName || asFloat(v["size"]) != 1 || v["status"] != tt.status ||
				v["volume_type"] != "standard" || v["availability_zone"] != "pve1" {
				t.Fatalf("the new volume: %+v, want %q, 1 GB, %s, of type standard on pve1", v, tt.wantName, tt.status)
			}
		})
	}
	// A type that is not the default one: the volume is of the type named, on that type's storage.
	t.Run("a type that is not the default", func(t *testing.T) {
		s := newSite(t)
		if code, body := s.create(`{"sizeGiB":1,"type":"bulk"}`); code != http.StatusOK {
			t.Fatalf("answer = %d %s, want 200", code, body)
		}
		row, err := s.repo.FindByServiceIDAndExternalID(ctx, "svc", "nas:vm-200-disk-0")
		if err != nil || row == nil {
			t.Fatalf("the row of the new volume nas:vm-200-disk-0: %+v, %v", row, err)
		}
		if v, _ := row.Data["volume"].(map[string]any); v["volume_type"] != "bulk" || v["storage"] != "nas" {
			t.Fatalf("the new volume: %+v, want type bulk on the storage nas", v)
		}
	})
}
