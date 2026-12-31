package registrymirror

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/registry"
	"github.com/mutex-solutions/proxcloud/pkg/safeurl"
)

const accept = "application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json"

func allowDial(_, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil || ap.Port() != 443 || safeurl.Blocked(ap.Addr()) {
		return errors.New("expected public HTTPS address")
	}
	return nil
}

func publicURL(u *url.URL) bool {
	return u.Scheme == "https" && u.User == nil && u.Fragment == "" && (u.Host == u.Hostname() || u.Host == u.Hostname()+":443") && registry.MirrorHost(u.Hostname())
}

func sourceClient() *http.Client {
	d := net.Dialer{Timeout: 5 * time.Second, Control: allowDial}
	return &http.Client{Transport: &http.Transport{DialContext: d.DialContext, TLSHandshakeTimeout: 5 * time.Second, DisableCompression: true, ResponseHeaderTimeout: 20 * time.Second, IdleConnTimeout: time.Minute, MaxResponseHeaderBytes: 64 << 10}, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) > 5 || !publicURL(req.URL) {
			return http.ErrUseLastResponse
		}
		req.Header.Del("Authorization")
		req.Header.Del("Referer")
		return nil
	}}
}

// The operator's Check goes through the worker's actual egress policy. This
// fixed, unauthenticated ping is not an arbitrary URL or a project pull.
func (w *Worker) egress(out http.ResponseWriter, r *http.Request) {
	host := r.URL.Query().Get("host")
	switch host {
	case "docker.io":
		host = "registry-1.docker.io"
	case "ghcr.io", "quay.io", "registry.k8s.io":
	default:
		out.WriteHeader(400)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+host+"/v2/", nil)
	if err != nil {
		out.WriteHeader(503)
		return
	}
	res, err := w.public.Do(req)
	if err != nil {
		out.WriteHeader(503)
		return
	}
	res.Body.Close()
	if res.StatusCode == http.StatusOK || res.StatusCode == http.StatusUnauthorized {
		out.WriteHeader(204)
		return
	}
	out.WriteHeader(503)
}

var challengeField = regexp.MustCompile(`(?i)(?:^|,)[ \t]*(realm|service)="([^"\\]*)"`)

// Accept a challenge only from the configured upstream, not a redirect.
// Construct the scope ourselves and never forward a login on redirects.
func (j *copyJob) login(res *http.Response) int {
	_, host, repo, _ := j.req.Parts()
	if host == "docker.io" {
		host = "registry-1.docker.io"
	}
	if res.Request.URL.Host != host {
		return 401
	}
	scheme, params, _ := strings.Cut(res.Header.Get("WWW-Authenticate"), " ")
	if strings.EqualFold(scheme, "basic") && j.Username != "" {
		r := &http.Request{Header: make(http.Header)}
		r.SetBasicAuth(j.Username, j.Password)
		j.auth = r.Header.Get("Authorization")
		j.probeURL = "https://" + host + "/v2/"
		return 200
	}
	if !strings.EqualFold(scheme, "bearer") {
		return 401
	}
	fields := map[string]string{}
	for _, m := range challengeField.FindAllStringSubmatch(params, -1) {
		fields[strings.ToLower(m[1])] = m[2]
	}
	realm, err := url.Parse(fields["realm"])
	if err != nil || !publicURL(realm) {
		return 401
	}
	// A challenge may name any URL. Do not let it choose another recipient
	// for a project login. Docker Hub's separate auth service is explicit.
	if j.Username != "" && realm.Hostname() != host && !(host == "registry-1.docker.io" && realm.Hostname() == "auth.docker.io") {
		return 401
	}
	q := url.Values{}
	if service := fields["service"]; service != "" {
		q.Set("service", service)
	}
	realm.RawQuery = q.Encode()
	j.probeURL = realm.String()
	q.Set("scope", "repository:"+repo+":pull")
	realm.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(j.ctx, "GET", realm.String(), nil)
	if err != nil {
		return 401
	}
	if j.Username != "" {
		req.SetBasicAuth(j.Username, j.Password)
	}
	token, err := j.fetch(req)
	if err != nil {
		return 503
	}
	defer token.Body.Close()
	if token.StatusCode != 200 {
		return j.failure(token)
	}
	var t struct {
		Token  string `json:"token"`
		Access string `json:"access_token"`
	}
	if json.NewDecoder(io.LimitReader(token.Body, 64<<10)).Decode(&t) != nil {
		return 401
	}
	if t.Token == "" {
		t.Token = t.Access
	}
	if t.Token == "" {
		return 401
	}
	j.auth = "Bearer " + t.Token
	return 200
}

// Only an unscoped refusal of the login itself can stop the whole mirror.
// No login, no trusted challenge, or a cached denial proves nothing about it.
func (j *copyJob) denial() (status int, imageOnly bool) {
	if j.Username == "" || j.probeURL == "" {
		return 401, true
	}
	req, err := http.NewRequestWithContext(j.ctx, http.MethodGet, j.probeURL, nil)
	if err != nil {
		return 503, false
	}
	req.SetBasicAuth(j.Username, j.Password)
	res, err := j.fetch(req)
	if err != nil {
		return 503, false
	}
	defer res.Body.Close()
	if res.StatusCode == 200 {
		return 401, true
	}
	code := j.failure(res)
	// Redirects strip Authorization, so a refusal there isn't a login failure.
	return code, code == 401 && res.Request.Header.Get("Authorization") == ""
}

func (j *copyJob) failure(res *http.Response) int {
	switch res.StatusCode {
	case 401, 403:
		return 401
	case 429:
		raw := res.Header.Get("Retry-After")
		if seconds, err := strconv.ParseUint(raw, 10, 32); err == nil {
			j.retry = time.Now().Add(time.Duration(seconds) * time.Second)
		} else {
			j.retry, _ = http.ParseTime(raw)
		}
		return 429
	default:
		return 503
	}
}

func rate(s string) string {
	n, _, _ := strings.Cut(s, ";")
	if _, err := strconv.ParseUint(n, 10, 32); err != nil {
		return ""
	}
	return n
}

// A copy holds one of the site's few slots, so its source must not get to hold it for the whole hour: one that goes
// silent, or falls behind a floor, ends the copy.
// ponytail: a source just above the floor still holds its slot until the hour ends, at the price of really sending that
// much.
var (
	sourceStall = time.Minute     // nothing received for this long
	sourceGrace = 3 * time.Minute // what a copy's source gets on top of sourceMinRate
)

// sourceMinRate is what the source has to average, in bytes a second. A layer that is cut starts again from zero, so the
// floor has to stay under what a slow uplink shared by all copies gives each of them, or a large layer never arrives.
const sourceMinRate = 128 << 10

// fetch sends req to the source. What it waits for the answer and for its body counts against the job: many small
// answers must not each start with a new grace. The time a slow registry of ours takes to store the body does not count.
func (j *copyJob) fetch(req *http.Request) (*http.Response, error) {
	ctx, cancel := context.WithCancel(req.Context())
	b := &sourceBody{j: j, cancel: cancel}
	var res *http.Response
	_, err := b.timed(func() (_ int, err error) {
		res, err = j.worker.public.Do(req.WithContext(ctx))
		return 0, err
	})
	if err != nil {
		cancel()
		return nil, err
	}
	b.ReadCloser, res.Body = res.Body, b
	return res, nil
}

type sourceBody struct {
	io.ReadCloser
	j      *copyJob
	cancel context.CancelFunc
}

func (b *sourceBody) timed(wait func() (int, error)) (int, error) {
	earned := time.Duration(b.j.received.Load()/sourceMinRate) * time.Second
	timer := time.AfterFunc(min(sourceStall, sourceGrace+earned-time.Duration(b.j.waited.Load())), func() {
		b.j.slow.Store(true)
		b.cancel()
	})
	defer timer.Stop()
	start := time.Now()
	n, err := wait()
	b.j.received.Add(int64(n))
	b.j.waited.Add(int64(time.Since(start)))
	return n, err
}

func (b *sourceBody) Read(p []byte) (int, error) {
	return b.timed(func() (int, error) { return b.ReadCloser.Read(p) })
}

func (b *sourceBody) Close() error {
	defer b.cancel()
	return b.ReadCloser.Close()
}

func (j *copyJob) read(method, path string) (*http.Response, int) {
	return j.readOnce(method, path, true)
}

// readOnce logs in after a 401, when it may: the first one of a copy asks for a login, and a later one can mean that the
// token has ended (Docker Hub's last about five minutes). A 401 right after a login is a refusal.
func (j *copyJob) readOnce(method, path string, login bool) (*http.Response, int) {
	req, err := http.NewRequestWithContext(j.ctx, method, j.source+path, nil)
	if err != nil {
		return nil, 503
	}
	req.Header.Set("Accept", accept)
	if j.auth != "" {
		req.Header.Set("Authorization", j.auth)
	}
	res, err := j.fetch(req)
	if err != nil {
		return nil, 503
	}
	if res.Header.Get("RateLimit-Limit") != "" {
		j.limit = rate(res.Header.Get("RateLimit-Limit"))
		j.remaining = rate(res.Header.Get("RateLimit-Remaining"))
	}
	if res.StatusCode == 200 {
		return res, 200
	}
	res.Body.Close()
	if res.StatusCode == 401 && login {
		if code := j.login(res); code != 200 {
			return nil, code
		}
		return j.readOnce(method, path, false)
	}
	if res.StatusCode == 404 && path == "manifests/"+j.req.Tag {
		return nil, 404
	}
	return nil, j.failure(res)
}
