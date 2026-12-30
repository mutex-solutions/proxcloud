package registryfront

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/registry"
)

var mirrorClient = &http.Client{Timeout: 61 * time.Second, Transport: &http.Transport{DialContext: (&net.Dialer{Timeout: 3 * time.Second}).DialContext, IdleConnTimeout: time.Minute}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

// The worker never receives a customer's pass. An unavailable worker, an
// exhausted quota or a refused upstream login must not strand a cached tag.
func (f *Front) resolveMirror(w http.ResponseWriter, r *http.Request, rt route, token string) bool {
	status := http.StatusServiceUnavailable
	if f.MirrorURL != "" {
		body, _ := json.Marshal(registry.MirrorRequest{Repository: rt.name, Tag: rt.ref})
		req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, f.MirrorURL+"/resolve", bytes.NewReader(body))
		if err == nil {
			if res, err := mirrorClient.Do(req); err == nil {
				res.Body.Close()
				status = res.StatusCode
				if status == http.StatusOK {
					return true
				}
				if status == http.StatusNotFound {
					refuse(w, 404, "MANIFEST_UNKNOWN", "this tag is not at the upstream registry")
					return false
				}
			}
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, f.zot.JoinPath(r.URL.Path).String(), nil)
	if err == nil {
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", r.Header.Get("Accept"))
		req.Host = f.Host
		if res, err := f.transport.RoundTrip(req); err == nil {
			res.Body.Close()
			if res.StatusCode == 200 {
				return true
			}
		}
	}
	switch status {
	case 429:
		w.Header().Set("Retry-After", "5")
		refuse(w, 429, "TOOMANYREQUESTS", "mirror busy or upstream rate limit reached, try again")
	case 403:
		refuse(w, 403, "DENIED", "registry quota reached: delete images or increase the project quota")
	case 401:
		refuse(w, 403, "DENIED", "the upstream registry refused the mirror login")
	default:
		refuse(w, 503, "UNKNOWN", "the mirror cannot fetch this image, try again")
	}
	return false
}
