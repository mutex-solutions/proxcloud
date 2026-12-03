package project

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// A delete goes on when its client hangs up: the backend destroys the resource either way, and the archive of the
// row that follows must not be cancelled, or the row is billed for a resource that is gone.
func TestDeleteOutlivesItsRequest(t *testing.T) {
	parent, hangUp := context.WithCancel(httpx.WithRC(context.Background(), &httpx.RequestContext{Sub: "u1"}))
	r, cancel := detachedDelete(httptest.NewRequest("DELETE", "/project/p1/cloud/r1", nil).WithContext(parent))
	defer cancel()
	hangUp()
	if err := r.Context().Err(); err != nil {
		t.Fatalf("the delete's context ended with the client's: %v", err)
	}
	if rc := httpx.RC(r.Context()); rc == nil || rc.Sub != "u1" {
		t.Fatal("the delete lost who asked for it")
	}
	deadline, ok := r.Context().Deadline()
	if !ok || time.Until(deadline) > cloudDeleteTimeout || time.Until(deadline) < cloudDeleteTimeout-time.Minute {
		t.Fatalf("deadline = %v %v, want about %s from now", deadline, ok, cloudDeleteTimeout)
	}
	cancel()
	if r.Context().Err() == nil {
		t.Fatal("the delete's own cancel does not end it")
	}
}
