package sso

import (
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func TestVaultSessionProvenance(t *testing.T) {
	const issuer, client = "https://id.test/realms/main", "console"
	s := &Service{opt: Options{MainIssuer: issuer, OperatorClients: []string{"operator"}}, unmarked: known("customer")}
	s.snap.cur, s.snap.load = &snapshot{}, time.Now()
	base := httpx.RequestContext{Sub: "customer", Issuer: issuer, Azp: client, SSOScope: true}
	if s.GuardVault(t.Context(), &base, client) != "" {
		t.Fatal("interactive login refused")
	}
	for _, mutate := range []func(*httpx.RequestContext){
		func(rc *httpx.RequestContext) { rc.PAT = true },
		func(rc *httpx.RequestContext) { rc.Issuer = "another" },
		func(rc *httpx.RequestContext) { rc.Azp = "operator" },
		func(rc *httpx.RequestContext) { rc.SSOScope = false },
		func(rc *httpx.RequestContext) { rc.SigV4KeyID = "machine" },
		func(rc *httpx.RequestContext) { rc.ProjectToken = &httpx.ProjectToken{Level: "full"} },
		func(rc *httpx.RequestContext) { rc.IdP = "org-0123456789ab" },
	} {
		rc := base
		mutate(&rc)
		if s.GuardVault(t.Context(), &rc, client) == "" {
			t.Fatal("unproven source accepted")
		}
	}
	s.snap.load = time.Now().Add(-time.Minute)
	if s.GuardVault(t.Context(), &base, client) != RefusedUnavailable {
		t.Fatal("stale snapshot used when rule source is unavailable")
	}
}
