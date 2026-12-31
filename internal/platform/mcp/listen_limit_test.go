package mcp

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/pkg/httpx"
)

// One principal holds at most maxListens subscriptions/listen streams. The next one is answered with an error at once,
// another principal is not affected, and a client that leaves gives its place back.
func TestListenStreamsPerPrincipalAreLimited(t *testing.T) {
	h := testHandler()
	gate := h.gate()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gate.ServeHTTP(w, r.WithContext(httpx.WithRC(r.Context(), &httpx.RequestContext{Sub: r.Header.Get("X-Test-Sub"), Issuer: h.mainIssuer, PAT: true})))
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// listen opens one stream and answers its first event, or the whole body of a refusal.
	listen := func(sub string) (first string, leave func()) {
		t.Helper()
		ctx, leave := context.WithCancel(ctx)
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL, strings.NewReader(
			`{"jsonrpc":"2.0","id":1,"method":"subscriptions/listen","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28",`+
				`"io.modelcontextprotocol/clientInfo":{"name":"t","version":"1"},"io.modelcontextprotocol/clientCapabilities":{}},`+
				`"notifications":{"toolsListChanged":true}}}`))
		for k, v := range map[string]string{"Content-Type": "application/json", "Accept": "application/json, text/event-stream",
			"Mcp-Protocol-Version": "2026-07-28", "Mcp-Method": "subscriptions/listen", "Authorization": "Bearer t", "X-Test-Sub": sub} {
			req.Header.Set(k, v)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { leave(); res.Body.Close() })
		first, err = bufio.NewReader(res.Body).ReadString('}')
		if err != nil && err != io.EOF {
			t.Fatal(err)
		}
		return first, leave
	}
	const opened, refused = "subscriptions/acknowledged", "Too many open subscriptions/listen streams"
	var leave func()
	for i := range maxListens {
		var first string
		if first, leave = listen("u1"); !strings.Contains(first, opened) {
			t.Fatalf("stream %d: %q", i+1, first)
		}
	}
	if first, _ := listen("u1"); !strings.Contains(first, refused) {
		t.Fatalf("over the limit: %q", first)
	}
	if first, _ := listen("u2"); !strings.Contains(first, opened) {
		t.Fatalf("another principal: %q", first)
	}
	leave()
	for {
		first, _ := listen("u1")
		if strings.Contains(first, opened) {
			break
		}
		if ctx.Err() != nil || !strings.Contains(first, refused) {
			t.Fatalf("after one client left: %q", first)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
