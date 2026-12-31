package pve

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"
)

func TestCloneMadeNothing(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{nil, false},
		{errors.New("connection reset"), false},
		{&APIError{Status: 500, Message: "unable to create VM 150: config file already exists"}, true},
		{&APIError{Status: 500, Message: "can't lock file '/var/lock/qemu-server/lock-9010.conf' - got timeout"}, true},
		{&APIError{Status: 400, Errors: map[string]string{"newid": "VM 150 already exists on node 'pve2'"}}, true},
		{&APIError{Status: 403, Message: "Permission check failed"}, true},
		{&APIError{Status: 408, Message: "Request Timeout"}, false},
		{&APIError{Status: 500, Message: "something else"}, false},
		{&APIError{Status: 595, Message: "Connection timed out"}, false},
		{&TaskFailedError{ExitStatus: "unable to create VM 150: config file already exists"}, true},
		{&TaskFailedError{ExitStatus: "unable to create VM 151: config file already exists"}, false},
		{&TaskFailedError{ExitStatus: "clone failed: no space left"}, false},
	} {
		if got := CloneMadeNothing(tc.err, 150); got != tc.want {
			t.Errorf("%v: %t", tc.err, got)
		}
	}
}

// A runner takes its number under the lock of the server creates, and the slot stores it before the request.
func TestCloneRunnerTakesItsNumberUnderTheLock(t *testing.T) {
	held, stored := false, 0
	_, c := fakePVE(t, fakeRoutes{
		"GET /api2/json/cluster/nextid": func(w http.ResponseWriter, r *http.Request) {
			if !held {
				t.Error("asked for a number without the lock")
			}
			if r.URL.Query().Get("vmid") != "" { // the clone's config is there
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, `{"errors":{"vmid":"VM 150 already exists"}}`)
				return
			}
			fmt.Fprint(w, `{"data":"150"}`)
		},
		"POST /api2/json/nodes/pve1/qemu/9010/clone": func(w http.ResponseWriter, r *http.Request) {
			if !held || stored != 150 || r.FormValue("newid") != "150" {
				t.Errorf("clone to %s with %d stored, lock %t", r.FormValue("newid"), stored, held)
			}
			fmt.Fprint(w, `{"data":"UPID:pve1:clone"}`)
		},
	})
	s := &Service{C: c, ServiceID: "compute"}
	s.FirewallLock = func(ctx context.Context, name string, _, _ time.Duration) (context.Context, func(), bool, error) {
		if name != "pve-vmid-compute" {
			t.Errorf("lock %q", name)
		}
		held = true
		return ctx, func() { held = false }, true, nil
	}
	up, err := s.CloneRunner(t.Context(), "pve1", 9010, CloneOpts{Name: "n"}, func(_ context.Context, id int) error { stored = id; return nil })
	if err != nil || up != "UPID:pve1:clone" || held {
		t.Fatal(up, err, held)
	}
	refused := errors.New("no admission")
	if _, err := s.CloneRunner(t.Context(), "pve1", 1, CloneOpts{}, func(context.Context, int) error { return refused }); err != refused {
		t.Fatal("sent a clone past its fence:", err)
	}
}
