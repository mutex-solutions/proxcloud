package pve

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestGrantExistingClusterGPUsStopsNewWritesOnLeaseLoss(t *testing.T) {
	for _, tc := range []struct {
		name      string
		cancelAt  string
		refuseAt  string
		wantCalls []string
	}{
		{name: "lost-before-grant", cancelAt: "before"},
		{name: "lost-during-second-grant", cancelAt: "second", wantCalls: []string{"grant first", "grant second"}},
		{name: "refused-second-grant", refuseAt: "second", wantCalls: []string{"grant first", "grant second", "revoke first"}},
		{name: "lost-during-rollback", refuseAt: "third", cancelAt: "revoke first", wantCalls: []string{"grant first", "grant second", "grant third", "revoke first"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			work, loseLease := context.WithCancel(t.Context())
			defer loseLease()
			var mu sync.Mutex
			var calls []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPut || r.URL.Path != "/api2/json/access/acl" {
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
					return
				}
				if err := r.ParseForm(); err != nil {
					t.Error(err)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				mapping := strings.TrimPrefix(r.Form.Get("path"), "/mapping/pci/")
				verb := "grant"
				if r.Form.Get("delete") == "1" {
					verb = "revoke"
				}
				call := verb + " " + mapping
				mu.Lock()
				defer mu.Unlock()
				if work.Err() != nil {
					t.Errorf("new ACL request after lease loss: %s", call)
				}
				calls = append(calls, call)
				if (verb == "grant" && mapping == tc.cancelAt) || call == tc.cancelAt {
					loseLease() // this request already reached Proxmox; the reply is not authoritative
					select {
					case <-r.Context().Done():
					case <-time.After(2 * time.Second):
						t.Error("in-flight request did not use the canceled lease context")
					}
					return
				}
				if verb == "grant" && mapping == tc.refuseAt {
					w.WriteHeader(http.StatusForbidden)
				}
				fmt.Fprint(w, `{"data":null}`)
			}))
			defer srv.Close()
			c, err := New(Config{APIURL: srv.URL, TokenID: "fake@pve!test", Secret: "fake"})
			if err != nil {
				t.Fatal(err)
			}
			if tc.cancelAt == "before" {
				loseLease()
			}
			err = c.GrantExistingClusterGPUs(work, "pc-c-1", []string{"first", "second", "third"})
			if (tc.refuseAt != "" && !IsForbidden(err)) || (tc.refuseAt == "" && !errors.Is(err, context.Canceled)) {
				t.Errorf("unexpected grant error: %v", err)
			}
			mu.Lock()
			defer mu.Unlock()
			if !slices.Equal(calls, tc.wantCalls) {
				t.Errorf("ACL requests: %v; want %v", calls, tc.wantCalls)
			}
		})
	}
}
