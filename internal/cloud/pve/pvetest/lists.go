package pvetest

import (
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
)

var listValue = regexp.MustCompile(`"(content|content-dirs|nodes|exitnodes)":"[^"]*,[^"]*"`)

// ShuffleLists answers the reads of storages and SDN zones as Proxmox does: a list value is joined from the keys of a
// Perl hash (PVE::Storage::Plugin encode_value), so each answer has it in another order.
func ShuffleLists(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(r.URL.Path, "/api2/json")
		if r.Method != http.MethodGet || path != "/storage" && !strings.HasPrefix(path, "/storage/") && path != "/cluster/sdn/zones" {
			next.ServeHTTP(w, r)
			return
		}
		rec := httptest.NewRecorder()
		next.ServeHTTP(rec, r)
		w.WriteHeader(rec.Code)
		_, _ = io.WriteString(w, listValue.ReplaceAllStringFunc(rec.Body.String(), func(s string) string {
			i := strings.Index(s, `:"`) + 2
			l := strings.Split(s[i:len(s)-1], ",")
			rand.Shuffle(len(l), func(a, b int) { l[a], l[b] = l[b], l[a] })
			return s[:i] + strings.Join(l, ",") + `"`
		}))
	})
}
