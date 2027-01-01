package auth

import (
	"fmt"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func TestEntraClaims(t *testing.T) {
	const tid, oid, home = "aaaaaaaa-0000-4000-8000-00000000000a", "bbbbbbbb-0000-4000-8000-00000000000b", "cccccccc-0000-4000-8000-00000000000c"
	full := &httpx.EntraClaims{Tenant: tid, Object: oid, Home: home, Email: "kate@partner.test", EmailOwner: true}
	a, request := signInRealm(t)
	for _, c := range []struct {
		name, claims string
		want         *httpx.EntraClaims
	}{
		{"without the claims", `"email":"kate@partner.test"`, nil},
		{"all five", `"entra_tid":"` + tid + `","entra_oid":"` + oid + `","entra_idp":"https://sts.windows.net/` + home + `/","entra_email":"kate@partner.test","entra_edov":"true"`, full},
		{"lists of one", `"entra_tid":["` + tid + `"],"entra_oid":["` + oid + `"],"entra_idp":["https://sts.windows.net/` + home + `/"],"entra_email":["kate@partner.test"],"entra_edov":["1"]`, full},
		{"a longer list names nothing", `"entra_tid":"` + tid + `","entra_oid":["` + oid + `","` + home + `"],"entra_edov":["true","true"]`, &httpx.EntraClaims{Tenant: tid}},
		{"no text", `"entra_tid":"` + tid + `","entra_oid":7,"entra_email":{}`, &httpx.EntraClaims{Tenant: tid}},
	} {
		rc, ok := a.authenticate(request(fmt.Sprintf(`"sub":"user","exp":%d,%s`, time.Now().Add(time.Minute).Unix(), c.claims)))
		if !ok {
			t.Errorf("%s: refused", c.name)
			continue
		}
		if (rc.Entra == nil) != (c.want == nil) || rc.Entra != nil && *rc.Entra != *c.want {
			t.Errorf("%s: %+v, want %+v", c.name, rc.Entra, c.want)
		}
	}
}
