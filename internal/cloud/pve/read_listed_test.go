package pve

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// Everything that lists the VMs and then reads each one meets VM 107 while it is destroyed (Proxmox takes it out of its
// pool first, so the token's reads answer 403), moved, or hidden from the token. A VM that is gone holds nothing and fails
// nobody; one that is there is counted, and is an error when it cannot be read. The delete of a group is stricter: a VM
// that stays in the list and is not where the list says may be on its way to another node, so it refuses.
func TestAVMThatGoesBetweenTheListAndItsRead(t *testing.T) {
	pause := looksPause
	looksPause = time.Millisecond
	t.Cleanup(func() { looksPause = pause })
	path := regexp.MustCompile(`^/api2/json/nodes/(n[12])/qemu/(\d+)/(config|firewall/rules)$`)
	readers := map[string]func(ctx context.Context, s *Service) ([]int, error){
		"addresses": func(ctx context.Context, s *Service) (ids []int, err error) {
			list, err := s.GuestAddresses(ctx, "pub")
			for _, a := range list {
				ids = append(ids, a.VMID)
			}
			return ids, err
		},
		"GPUs": func(ctx context.Context, s *Service) (ids []int, err error) {
			uses, _, _, err := s.gpuUses(ctx, map[string]bool{"n1": true, "n2": true}, nil)
			for _, u := range uses {
				if len(u.devs) > 0 {
					ids = append(ids, u.by.VMID)
				}
			}
			return ids, err
		},
		"servers on a network": func(ctx context.Context, s *Service) (ids []int, err error) {
			list, err := s.VnetVMs(ctx, "p1", "pub")
			for _, v := range list {
				id, _ := strconv.Atoi(v)
				ids = append(ids, id)
			}
			return ids, err
		},
		"users of a group": func(ctx context.Context, s *Service) (ids []int, err error) {
			names, err := s.groupUsers(ctx, "p1", "g1", "")
			for _, n := range names {
				id, _ := strconv.Atoi(strings.TrimPrefix(n, "vm-"))
				ids = append(ids, id)
			}
			return ids, err
		},
		"members of a group": func(ctx context.Context, s *Service) (ids []int, err error) {
			refs, err := s.groupRefs(ctx, "p1")
			for _, r := range refs["g1"] {
				ids = append(ids, r.VMID)
			}
			return ids, err
		},
		"servers of a group": func(ctx context.Context, s *Service) ([]int, error) { return s.GroupServers(ctx, "p1", "g1") },
		"rules that name a lost group": func(ctx context.Context, s *Service) (ids []int, err error) {
			_, _, err = s.C.missingFirewallRefs(ctx, func(_ context.Context, vm ClusterResource, _ string) bool {
				ids = append(ids, vm.VMID)
				return true
			})
			return ids, err
		},
	}
	for name, tc := range map[string]struct {
		refuse int    // what n1 answers to a read of VM 107
		after  string // the node VM 107 is listed on after that, "" = no longer
		want   []int  // nil: an error
	}{
		"destroyed, out of its pool": {http.StatusForbidden, "", []int{101}},
		"destroyed":                  {http.StatusInternalServerError, "", []int{101}},
		"destroyed, the list lags":   {http.StatusInternalServerError, "n1", []int{101}},
		"moved":                      {http.StatusInternalServerError, "n2", []int{101, 107}},
		"hidden from the token":      {http.StatusForbidden, "n1", nil},
	} {
		for what, read := range readers {
			t.Run(name+"/"+what, func(t *testing.T) {
				var mu sync.Mutex
				refused := false
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					mu.Lock()
					defer mu.Unlock()
					m := path.FindStringSubmatch(r.URL.Path)
					switch {
					case r.URL.Path == "/api2/json/cluster/resources" && r.URL.Query().Get("type") == "vm":
						row := `{"type":"qemu","vmid":%[1]d,"name":"vm-%[1]d","node":"%[2]s","pool":"pc-p1","status":"running"}`
						rows := fmt.Sprintf(row, 101, "n1")
						if !refused {
							rows += "," + fmt.Sprintf(row, 107, "n1")
						} else if tc.after != "" {
							rows += "," + fmt.Sprintf(row, 107, tc.after)
						}
						fmt.Fprintf(w, `{"data":[%s]}`, rows)
					case m == nil:
						fmt.Fprint(w, `{"data":[]}`)
					case m[2] == "107" && m[1] == "n1":
						refused = true
						w.WriteHeader(tc.refuse)
						if tc.refuse != http.StatusForbidden {
							fmt.Fprint(w, `{"errors":{"vmid":"Configuration file 'nodes/n1/qemu-server/107.conf' does not exist"}}`)
						}
					case m[3] == "config":
						fmt.Fprintf(w, `{"data":{"net0":"virtio=BC:24:11:00:00:01,bridge=pub","ipconfig0":"ip=198.51.100.%s/24","hostpci0":"mapping=gpu0"}}`, m[2])
					default:
						fmt.Fprint(w, `{"data":[{"pos":0,"type":"group","action":"g1","enable":1}]}`)
					}
				}))
				defer srv.Close()
				s, err := NewService(Config{APIURL: srv.URL, TokenID: "t", Secret: "s"}, "svc", "pc-")
				if err != nil {
					t.Fatal(err)
				}
				got, err := read(t.Context(), s)
				slices.Sort(got)
				got = slices.Compact(got)
				if what == "users of a group" && tc.after == "n1" && tc.refuse != http.StatusForbidden {
					var conflict *ConflictError
					if !errors.As(err, &conflict) || !strings.Contains(err.Error(), "VM 107") {
						t.Fatalf("%v, %v: want a conflict that names the VM", got, err)
					}
					return
				}
				if tc.want == nil {
					if err == nil || !strings.Contains(err.Error(), "VM 107") || !strings.Contains(err.Error(), "token") {
						t.Fatalf("%v, %v: want an error that names the VM and the token", got, err)
					}
					return
				}
				if err != nil || !slices.Equal(got, tc.want) {
					t.Fatalf("%v, %v: want %v", got, err, tc.want)
				}
			})
		}
	}
}
