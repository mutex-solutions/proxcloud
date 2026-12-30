package mcp

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/pkg/auth"
	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

func TestVaultMetadataToolBoundary(t *testing.T) {
	var tool toolDef
	count := 0
	for _, d := range clientTools {
		if strings.Contains(d.path, "/vault") || strings.Contains(d.name, "vault") {
			tool = d
			count++
		}
	}
	if count != 1 || tool.name != vaultToolName || tool.path != vaultToolPath || tool.method != "GET" || !tool.strict || !toolAnnotations(tool).ReadOnlyHint || len(tool.params) != 3 {
		t.Fatal("Vault must have one fixed client metadata read")
	}
	for _, d := range adminAllTools() {
		if strings.Contains(d.path, "/vault") || strings.Contains(d.name, "vault") {
			t.Fatal("operator tool exposed")
		}
	}
	for _, p := range tool.params {
		if !p.required || p.typ != "string" || p.in != "query" && p.in != "path" {
			t.Fatal("unbounded selector")
		}
	}
	h := testHandler()
	ctx := context.WithValue(t.Context(), credKey{}, cred{jwt: "fixture"})
	calls := 0
	h.SetRoot(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Method != "GET" || r.URL.RequestURI() != "/api/v1/project/0123456789abcdef01234567/vault/metadata?location=site&serviceId=store" || r.ContentLength != 0 {
			t.Fatal("unexpected destination")
		}
		rc := &httpx.RequestContext{Issuer: "customer", Sub: "member", Azp: clientID, Audience: []string{clientID}, SSOScope: true}
		if !VaultMetadataCaller(r.Context(), rc) || VaultMetadataCaller(auth.WithMCPDispatch(ctx), rc) {
			t.Fatal("generic dispatch treated as metadata")
		}
		for _, change := range []func(*httpx.RequestContext){
			func(c *httpx.RequestContext) { c.Azp = "console" }, func(c *httpx.RequestContext) { c.Audience = nil }, func(c *httpx.RequestContext) { c.SSOScope = false }, func(c *httpx.RequestContext) { c.PAT = true }, func(c *httpx.RequestContext) { c.ProjectToken = &httpx.ProjectToken{Level: "full"} }, func(c *httpx.RequestContext) { c.SigV4KeyID = "key" },
		} {
			bad := *rc
			change(&bad)
			if VaultMetadataCaller(r.Context(), &bad) {
				t.Fatal("wrong provenance accepted")
			}
		}
		io.WriteString(w, `{"data":{"secretCount":4,"keyCount":1,"secretLimit":100,"keyLimit":10},"private":"private-detail"}`)
	}))
	args := map[string]any{"id": "0123456789abcdef01234567", "serviceId": "store", "location": "site"}
	code, b, err := h.dispatch(ctx, tool, args)
	if err != nil || code != 200 || strings.Contains(string(b), "private") || !strings.Contains(string(b), `"secretCount":4`) {
		t.Fatal("metadata projection failed")
	}
	for _, bad := range []map[string]any{with(args, "private-argument", nil), with(args, "private-argument", "private-value"), with(args, "path", "orders/db"), with(args, "location", "https://example.invalid"), with(args, "id", "../secrets"), with(args, "serviceId", false), with(args, "id", nil)} {
		_, _, err := h.dispatch(ctx, tool, bad)
		if err == nil || strings.Contains(err.Error(), "private") {
			t.Fatal("invalid selector accepted or reflected")
		}
	}
	for _, route := range []string{"/reveal", "/approles", "/keys", "/enable"} {
		changed := tool
		changed.path += route
		if _, _, err := h.dispatch(ctx, changed, args); err == nil {
			t.Fatal("accepted a different route")
		}
	}
	if calls != 1 {
		t.Fatal("invalid argument reached the API")
	}
}

func TestVaultMetadataRejectsAmbiguousArguments(t *testing.T) {
	for _, raw := range []string{`{"id":"one","id":"two"}`, `{"id":"one","\u0069d":"two"}`, `{"id":[]} `, `{} {}`, `[]`, strings.Repeat("x", 2049)} {
		if _, err := vaultArguments([]byte(raw)); err == nil {
			t.Error("ambiguous input accepted")
		}
	}
}

func TestVaultMetadataResponseNeverRelaysErrorsOrNames(t *testing.T) {
	for _, body := range []string{`{"data":{"secretCount":1,"keyCount":0,"keyLimit":10,"secretLimit":100,"private":12}}`, `{"data":{"secretCount":null,"keyCount":0,"keyLimit":10,"secretLimit":100}}`, `{"data":{"secretCount":1,"keyCount":11,"keyLimit":10,"secretLimit":100}}`, `{"data":{"fields":{"private":"value"}}}`, `private detail`} {
		for _, status := range []int{200, 302, 403, 404, 503} {
			code, b, _ := vaultToolResponse(status, []byte(body))
			if code < 400 || len(b) != 0 {
				t.Fatal("untrusted tool result forwarded")
			}
		}
	}
}
