package project

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/client"
)

// A store installed again does not know the project's S3 user: the bucket create answers 409 with what to do,
// not a 500, and any other error keeps its answer.
func TestBucketCreateStoreUserMissing(t *testing.T) {
	const want = "The object store does not know this project's S3 user, for example because it was installed again. Rotate the S3 credentials of this project, then try again"
	w := httptest.NewRecorder()
	(&Handler{}).fail(w, bucketCreateConflict(fmt.Errorf("%w: pc-p1", client.ErrStoreUserMissing)))
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), want) {
		t.Fatalf("got %d %s, want 409 %q", w.Code, w.Body.String(), want)
	}
	if herr := bucketCreateConflict(fmt.Errorf("%w: photos", client.ErrBucketNameTaken)); herr == nil || herr.Status != http.StatusConflict || !strings.Contains(herr.Msg, "already taken") {
		t.Fatalf("a taken name: %+v", herr)
	}
	if herr := bucketCreateConflict(fmt.Errorf("%w: assets", client.ErrBucketNameReserved)); herr == nil || herr.Status != http.StatusBadRequest || !strings.Contains(herr.Msg, "reserved") {
		t.Fatalf("a reserved name: %+v", herr)
	}
	if herr := bucketCreateConflict(fmt.Errorf("rustfs: attach policy pc-p1: boom")); herr != nil {
		t.Fatalf("another error mapped to %+v", herr)
	}
}
