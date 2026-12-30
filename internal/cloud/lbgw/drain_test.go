package lbgw

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type drainFake struct {
	fakePortal
	calls     int
	confirmed bool
}

func (f *drainFake) LBDrainWait(ctx context.Context, c *Credential, id DrainIdentity) bool {
	d, ok := ctx.Deadline()
	if ok && time.Until(d) <= 3*time.Second && c.ID == "c1" && id.Infrastructure == "i1" {
		f.calls++
	}
	return f.confirmed
}

func TestDrainGatewayReadOnly(t *testing.T) {
	r := newRig()
	f := &drainFake{}
	r.h.Portal = f
	const body = `{"namespace":"pc-p1","machine":"m1","machineUID":"uid-1","infrastructure":"i1","providerID":"proxmox://worker"}`
	post := func(auth, data string, want int) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, DrainPath, strings.NewReader(data))
		req.Header.Set("Authorization", auth)
		w := httptest.NewRecorder()
		r.h.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("code=%d want %d", w.Code, want)
		}
	}
	const auth = "PVEAPIToken=lb@proxcloud!c1=s1"
	post("", body, 401)
	post("PVEAPIToken=lb@proxcloud!gone=s3", body, 401)
	post("PVEAPIToken=lb@proxcloud!c2=s2", body, 400)
	post(auth, body+"{}", 400)
	post(auth, strings.Replace(body, "machineUID", "clusterID", 1), 400)
	post(auth, body, 202)
	f.confirmed = true
	post(auth, body, 204)
	r.h.drainWaits["c1"] = true
	post(auth, body, 202)
	if f.calls != 2 || r.reg.seen != 0 || f.fakePortal.calls != 0 {
		t.Fatalf("wait=%d heartbeats=%d PUTs=%d", f.calls, r.reg.seen, f.fakePortal.calls)
	}
}
