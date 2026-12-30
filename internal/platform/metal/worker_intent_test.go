package metal

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func TestWorkerIntentClusterGuard(t *testing.T) {
	for _, tt := range []struct{ project, uid string }{{"p", "uid"}, {"p", "other"}, {"other", "uid"}, {"p", ""}} {
		err := workerClusterGuard("p", "uid", tt.project, tt.uid, nil)
		var he *httpx.HTTPError
		if !errors.As(err, &he) || he.Status != 409 {
			t.Errorf("held %+v: %v", tt, err)
		}
	}
	if err := workerClusterGuard("", "", "p", "", pgx.ErrNoRows); err != nil {
		t.Fatal(err)
	}
	err := errors.New("ledger offline")
	if got := workerClusterGuard("", "", "p", "", err); got != err {
		t.Fatal(got)
	}
}
