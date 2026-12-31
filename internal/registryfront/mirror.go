package registryfront

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/registry"
)

var mirrorClient = &http.Client{Timeout: 61 * time.Second, Transport: &http.Transport{DialContext: (&net.Dialer{Timeout: 3 * time.Second}).DialContext, IdleConnTimeout: time.Minute}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

func (f *Front) mirrorEgress(w http.ResponseWriter, r *http.Request) {
	if f.MirrorURL != "" {
		req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, f.MirrorURL+"/egress?host="+url.QueryEscape(r.URL.Query().Get("host")), nil)
		if err == nil {
			if res, err := mirrorClient.Do(req); err == nil {
				res.Body.Close()
				if res.StatusCode == 204 {
					w.WriteHeader(204)
					return
				}
			}
		}
	}
	w.WriteHeader(503)
}

// The portal passes only a temporary candidate id and test reference, not its
// credential. The worker gets the candidate directly from the portal.
func (f *Front) checkMirror(w http.ResponseWriter, r *http.Request) {
	var check registry.MirrorRequest
	if f.MirrorURL == "" || json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&check) != nil || check.CheckID == "" {
		w.WriteHeader(503)
		return
	}
	body, _ := json.Marshal(check)
	req, err := http.NewRequestWithContext(r.Context(), "POST", f.MirrorURL+"/resolve", bytes.NewReader(body))
	if err != nil {
		w.WriteHeader(503)
		return
	}
	res, err := mirrorClient.Do(req)
	if err != nil {
		w.WriteHeader(503)
		return
	}
	res.Body.Close()
	if res.StatusCode == 200 && res.Header.Get("Mirror-Checked") == check.CheckID {
		w.WriteHeader(204)
		return
	}
	if res.StatusCode == 401 || res.StatusCode == 404 {
		w.WriteHeader(403)
		return
	}
	w.WriteHeader(503)
}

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
		refuse(w, 403, "DENIED", "the upstream refused this image: check its name (official Docker Hub images need library/) or the rights of the mirror's login")
	default:
		refuse(w, 503, "UNKNOWN", "the mirror cannot fetch this image, try again")
	}
	return false
}
