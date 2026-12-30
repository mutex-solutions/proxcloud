package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/media"
)

type unconsumedUploadBody struct{ t *testing.T }

func (b unconsumedUploadBody) Read([]byte) (int, error) {
	b.t.Error("refused body was read")
	return 0, io.EOF
}

func TestMediaUploadRefusesSignedAndOversizedRequestsBeforeAuth(t *testing.T) {
	for _, def := range []int64{0, 1024, 64 << 20} {
		h := bodyLimit(def)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("refused request reached authentication") }))
		for _, tc := range []struct {
			method, path string
			length       int64
			signed       bool
			want         int
		}{
			{"PUT", "/api/v1/project/id/media/row/content?offset=0", media.UploadChunkSize + 1, false, 413},
			{"PUT", "/api/v1/project/id/media/row/content?offset=0", -1, true, 403},
			{"PUT", "/api/v1/project/p%2Fid/media/row/content?offset=0", -1, true, 403},
			{"HEAD", "/api/v1/project/id/media/row/content", -1, true, 403},
			{"POST", "/api/v1/project/id/media/row/complete", -1, true, 403},
		} {
			r := httptest.NewRequest(tc.method, tc.path, unconsumedUploadBody{t})
			r.ContentLength = tc.length
			if tc.signed {
				r.Header.Set("Authorization", "AWS4-HMAC-SHA256")
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != tc.want {
				t.Errorf("%s %s (default %d): got %d, want %d", tc.method, tc.path, def, w.Code, tc.want)
			}
			if w.Header().Get("Connection") != "close" {
				t.Error("HTTP/1 refusal did not stop implicit body draining")
			}
		}
	}
}
