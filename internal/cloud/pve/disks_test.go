package pve

import (
	"fmt"
	"net/http"
	"testing"
)

func TestNodeDisks(t *testing.T) {
	for _, tc := range []struct {
		name, data string
		want       int
	}{
		{"inventory", `[{"devpath":"/dev/sda","serial":" S-1 ","wwn":"w1","size":1024},{"serial":" unknown "},{"serial":" "}]`, 3},
		{"empty", `[]`, 0}, {"missing", `null`, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, c := fakePVE(t, map[string]func(http.ResponseWriter, *http.Request){
				"GET /api2/json/nodes/node1/disks/list": func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Query().Get("skipsmart") != "1" {
						t.Error("SMART probes were not skipped")
					}
					fmt.Fprintf(w, `{"data":%s}`, tc.data)
				},
			})
			disks, err := c.NodeDisks(t.Context(), "node1")
			if tc.want < 0 {
				if err == nil {
					t.Fatal("accepted missing disk list")
				}
				return
			}
			if err != nil || len(disks) != tc.want {
				t.Fatalf("disks: %v, %v", disks, err)
			}
			var found bool
			for _, d := range disks {
				if d.DevPath == "/dev/sda" {
					found = d.Serial == "S-1" && d.WWN == "w1" && d.Size == 1024
				} else if d.Serial != "" {
					t.Errorf("unexpected disk serial %q", d.Serial)
				}
			}
			if tc.want > 0 && !found {
				t.Fatalf("disk fields missing: %v", disks)
			}
		})
	}
}
