package admin

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/platform/audit"
	"github.com/mutex-solutions/proxcloud/internal/platformlife"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

const claimReq = `{"rev":2,"operation":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","namespaceUid":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb","confirm":"PREPARE RAFT CLAIM pi-0123abcd aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"}`

func TestVaultClaimRequest(t *testing.T) {
	if _, ok := decodeVaultClaim(strings.NewReader(claimReq), "pi-0123abcd"); !ok {
		t.Fatal("valid confirmation rejected")
	}
	for _, body := range []string{strings.Replace(claimReq, `"rev":2`, `"rev":2,"rev":1`, 1), strings.Replace(claimReq, `"rev":2`, `"REV":2`, 1), strings.Replace(claimReq, `"rev":2`, `"rev":0`, 1), strings.Replace(claimReq, "bbbbbbbb-", "BBBBBBBB-", 1), strings.Replace(claimReq, "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb", "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", 1), strings.Replace(claimReq, "PREPARE RAFT CLAIM", "PREPARE FRESH VAULT", 1), strings.Replace(claimReq, "{", `{"claimUid":"foreign",`, 1), claimReq + " {}"} {
		if _, ok := decodeVaultClaim(strings.NewReader(body), "pi-0123abcd"); ok {
			t.Fatal("admitted ambiguous request")
		}
	}
}

func TestVaultClaimRouteFences(t *testing.T) {
	for _, tc := range []struct {
		name     string
		identity *httpx.RequestContext
		want     int
		store    bool
	}{
		{"anonymous", nil, 403, true}, {"sigv4", &httpx.RequestContext{Sub: "admin", SigV4KeyID: "a"}, 403, true}, {"project", &httpx.RequestContext{Sub: "admin", ProjectToken: &httpx.ProjectToken{}}, 403, true}, {"pat", &httpx.RequestContext{Sub: "admin", PAT: true}, 403, true},
		{"customer realm", &httpx.RequestContext{Sub: "user", Issuer: "customer"}, 403, true}, {"wrong client", &httpx.RequestContext{Sub: "user", Issuer: "operator", Azp: "customer"}, 403, true}, {"platform off", &httpx.RequestContext{Sub: "user", Issuer: "operator", Azp: "console"}, 404, false}, {"no evidence", &httpx.RequestContext{Sub: "user", Issuer: "operator", Azp: "console"}, 503, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := Handler{adminIssuer: "operator", adminClientID: "console"}
			if tc.store {
				h.platform = &platformlife.Store{}
			}
			req := httptest.NewRequest("POST", "/", strings.NewReader(claimReq))
			if tc.identity != nil {
				req = req.WithContext(httpx.WithRC(req.Context(), tc.identity))
			}
			for _, handle := range []http.HandlerFunc{h.platformVaultPrepareClaim, h.platformVaultEnrollNative} {
				w := httptest.NewRecorder()
				handle(w, req)
				if w.Code != tc.want || w.Header().Get("Cache-Control") != "no-store" {
					t.Fatal(w.Code, w.Header())
				}
			}
		})
	}
	if !auditSkip("/api/v1/admin/platform/installations/pi-0123abcd/vault/prepare-claim") || !auditSkip("/api/v1/admin/platform/installations/pi-0123abcd/vault/enroll-native") {
		t.Fatal("generic audit would capture response")
	}
}

func TestVaultClaimAuditOrder(t *testing.T) {
	for _, tc := range []struct {
		mode  string
		want  int
		order []string
	}{
		{"success", 204, []string{"INTENT", "prepare", audit.OutcomeSuccess}}, {"deny intent", 503, []string{"INTENT"}}, {"lost", 409, []string{"INTENT", "prepare", audit.OutcomeFailure}}, {"lost success audit", 409, []string{"INTENT", "prepare", audit.OutcomeSuccess, audit.OutcomeFailure}}, {"lost failure audit", 503, []string{"INTENT", "prepare", audit.OutcomeFailure}},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			w := httptest.NewRecorder()
			var order []string
			log := func(ctx context.Context, outcome string) error {
				order = append(order, outcome)
				if tc.mode == "deny intent" && outcome == "INTENT" || tc.mode == "lost success audit" && outcome == audit.OutcomeSuccess || tc.mode == "lost failure audit" && outcome == audit.OutcomeFailure {
					return errors.New("fake audit failure")
				}
				return nil
			}
			claimAttempt(w, t.Context(), log, func(commit func(context.Context) error) error {
				order = append(order, "prepare")
				if tc.mode == "lost" || tc.mode == "lost failure audit" {
					return errors.New("upstream-private")
				}
				return commit(t.Context())
			})
			if w.Code != tc.want || !slices.Equal(order, tc.order) || tc.want == 204 && w.Body.Len() != 0 || strings.Contains(w.Body.String(), "upstream-private") {
				t.Fatal(w.Code, order, w.Body)
			}
		})
	}
}
