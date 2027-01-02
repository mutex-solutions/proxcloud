package project

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud"
	"github.com/mutex-solutions/proxcloud/internal/cloud/pve"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

// Whether a server can be protected is not known while the cluster does not answer: the page says that, and does not leave the
// switch off without a word.
func TestProtectionThatCouldNotBeAskedSaysSo(t *testing.T) {
	// The server's node is down, so its row is not refreshed and the handler needs no store.
	for name, tc := range map[string]struct {
		code         int
		status, want string
	}{
		"answers":        {http.StatusOK, `{"data":[{"type":"cluster","quorate":1,"nodes":1}]}`, "at least two nodes"},
		"does not reply": {http.StatusInternalServerError, `{}`, "The cluster could not be asked"},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				answer := `{"data":[]}`
				switch {
				case strings.HasSuffix(r.URL.Path, "/cluster/status"):
					w.WriteHeader(tc.code)
					answer = tc.status
				case strings.HasSuffix(r.URL.Path, "/cluster/resources") && r.URL.Query().Get("type") == "vm":
					answer = `{"data":[{"type":"qemu","vmid":101,"node":"n1","pool":"pc-p","status":"unknown"}]}`
				case strings.HasSuffix(r.URL.Path, "/cluster/resources") && r.URL.Query().Get("type") == "node":
					answer = `{"data":[{"type":"node","node":"n1","status":"offline"}]}`
				}
				_, _ = w.Write([]byte(answer))
			}))
			defer srv.Close()
			h := &Handler{pveFor: func(*externalservice.ExternalService) (*pve.Service, error) {
				return pve.NewService(pve.Config{APIURL: srv.URL, TokenID: "t", Secret: "s"}, "svc", "pc-")
			}}
			w := httptest.NewRecorder()
			h.pveProtectionAction(w, httptest.NewRequest(http.MethodPost, "/", nil), nil, &Project{ID: "p"}, &externalservice.ExternalService{ID: "svc"},
				&cloud.CloudResource{ExternalID: "101"}, "GET_PROTECTION")
			if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"available":false`) || !strings.Contains(w.Body.String(), tc.want) {
				t.Errorf("%d %s, want available false and %q", w.Code, w.Body, tc.want)
			}
		})
	}
}
