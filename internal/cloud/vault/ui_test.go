package vault

import (
	"net/http"
	"strings"
	"testing"
)

func TestConsoleAsset(t *testing.T) {
	var asked []string
	status, size := 200, 6
	c := fake(t, func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.Method+" "+r.RequestURI)
		if len(r.Header.Values("X-Vault-Token"))+len(r.Header.Values("X-Vault-Namespace")) != 0 || r.Header.Get("Accept-Encoding") != "gzip" {
			t.Error("a file is the same for everyone", r.Header)
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Content-Security-Policy", "default-src 'none'")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(strings.Repeat("a", size)))
	})
	a, err := c.Asset(t.Context(), "/ui/assets/vault-0a1b.js")
	if err != nil || string(a.Body) != "aaaaaa" || a.Type != "text/html; charset=utf-8" || a.Encoding != "gzip" || a.Policy != "default-src 'none'" || len(asked) != 1 || asked[0] != "GET /ui/assets/vault-0a1b.js" {
		t.Fatal(a, err, asked)
	}
	for _, path := range []string{"", "/ui", "/ui//", "/ui/../v1/sys/health", "/ui/a?b=c", "/ui/a%2fb", "/v1/sys/health"} {
		if _, err := c.Asset(t.Context(), path); err != ErrNotFound {
			t.Error(path, err)
		}
	}
	if len(asked) != 1 {
		t.Error("sent on", asked)
	}
	for code, want := range map[int]error{404: ErrNotFound, 403: ErrUnavailable, 307: ErrUnavailable, 503: ErrUnavailable} {
		status = code
		if _, err := c.Asset(t.Context(), UIRoot); err != want {
			t.Error(code, err)
		}
	}
	status, size = 200, maxAsset+1
	if _, err := c.Asset(t.Context(), UIRoot); err != ErrUnavailable {
		t.Error("a file over the limit", err)
	}
}
