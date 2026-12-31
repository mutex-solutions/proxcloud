// Package registryfront stands in front of the platform's container registry (Zot), in the same pod
// (cmd/sandbox-proxy, registry-front). Images use <project id>/<name> or t/<project id>/<template id>. The front holds each
// project's quota byte by byte, keeps free space on the volume, and keeps customers from what the portal owns. It also
// holds the border between projects by itself, from the path and the portal's pass alone: a mistake in Zot is not enough
// for one project to read the images of another.
//
//	GET /token     the login goes to the portal's token service, which answers a pass (5 minutes)
//	/v2/...        the distribution API, to Zot, for what the pass names
//	GET /usage     what each project has on the volume, for the portal
//	GET /activity  pushes and pulls since the last poll, for the portal
//
// Without a pass everything but /token is the 401 that starts the login.
package registryfront

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/http/httputil"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/registry"
)

// TokenRoute is the portal's token service, below its address.
const TokenRoute = "/api/v1/internal/registry/token"

const (
	// functionsPath and pinPrefix are the portal's: the images of function builds, and the tags that keep the image of
	// a deployment from the clean-up.
	functionsPath = "functions/"
	pinPrefix     = "proxcloud-"

	tokenRequests = 32 // open to the portal at a time

	maxManifest  = 4 << 20  // Zot refuses larger manifests
	manifestRoom = 64 << 20 // bodies being read, queued or sent, across all projects
	pinRoom      = 16 << 20 // keep room for the portal even when customers fill theirs

	tokenWait = 15 * time.Second // for a place among the token requests, and then for the portal
)

// stall is how long a client may neither send nor take a byte before its connection ends.
var stall = 2 * time.Minute

// Config is what the front is started with.
type Config struct {
	MirrorURL         string            // optional, the isolated pull-through worker, not the public upstream
	Host              string            // the registry as clients name it, host[:port]; every pass must be for it
	PortalURL         string            // https://host[:port] of the portal's API
	PassKey           ed25519.PublicKey // verifies the portal's passes
	Zot               string            // http://127.0.0.1:5000
	Storage           string            // Zot's storage directory
	UploadsPerProject int
	ReportDirectory   string // optional directory of pre-existing registry reports; not Zot's image storage
	Log               *slog.Logger
}

// Front is the handler. Run has to run beside it.
type Front struct {
	Config
	zot           *url.URL
	transport     *http.Transport // to Zot
	portal        *http.Client
	asking        chan struct{} // one place for each open token request to the portal
	ledger        *ledger
	activity      *activity
	manifestBytes atomic.Int64
	pinBytes      atomic.Int64
}

// New checks c and makes the front.
func New(c Config) (*Front, error) {
	zot, err := url.Parse(c.Zot)
	if err != nil || zot.Scheme != "http" || zot.Host == "" {
		return nil, fmt.Errorf("the address of Zot, %q, is not http://host:port", c.Zot)
	}
	// The login goes there. Plain http would show it to the network.
	if u, err := url.Parse(c.PortalURL); err != nil || u.Scheme != "https" || u.Host == "" || strings.Trim(u.Path, "/") != "" || u.RawQuery != "" || u.User != nil {
		return nil, errors.New("the portal's address is not https://host[:port]")
	}
	if c.Host == "" || strings.ContainsAny(c.Host, "/\" ") {
		return nil, fmt.Errorf("the registry's name %q is not host[:port]", c.Host)
	}
	if len(c.PassKey) != ed25519.PublicKeySize || c.Storage == "" || c.UploadsPerProject < 1 {
		return nil, errors.New("the pass key, the storage directory and the limit of uploads (1 or more) are required")
	}
	return &Front{Config: c, zot: zot,
		transport: &http.Transport{DialContext: (&net.Dialer{Timeout: 5 * time.Second}).DialContext, DisableCompression: true,
			MaxIdleConnsPerHost: 64, IdleConnTimeout: time.Minute},
		portal: &http.Client{Timeout: tokenWait,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		asking:   make(chan struct{}, tokenRequests),
		ledger:   newLedger(c.Storage, c.UploadsPerProject, c.Log),
		activity: newActivity()}, nil
}

// Run measures the volume until ctx ends. No upload is taken before the first measurement; pulls do not wait for it.
func (f *Front) Run(ctx context.Context) { f.ledger.run(ctx) }

// Ready asks Zot whether it serves.
func (f *Front) Ready(ctx context.Context) error {
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, f.zot.JoinPath("/readyz").String(), nil)
	if err != nil {
		return err
	}
	res, err := f.transport.RoundTrip(r)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("the answer of Zot is %d", res.StatusCode)
	}
	return nil
}

// namePart is one part of a repository's name in the distribution specification.
const namePart = `[a-z0-9]+(?:(?:\.|_|__|-+)[a-z0-9]+)*`

const digestPattern = `[a-z0-9]+(?:[+._-][a-z0-9]+)*:[0-9a-fA-F]{32,128}`

// routeRe takes the distribution API apart: name, kind, reference. The last parts name the kind, and a reference has no
// slash, so there is one way to read a path, for Zot as well. Zot's own paths (/v2/_zot, /metrics) do not match.
var routeRe = regexp.MustCompile(`^/v2/((?:` + namePart + `/)*` + namePart + `)/(?:` +
	`(tags)/(list)|(manifests)/([a-zA-Z0-9_][a-zA-Z0-9._-]{0,127}|` + digestPattern + `)|` +
	`(blobs|referrers)/(` + digestPattern + `)|(blobs/uploads)/([a-zA-Z0-9-]{0,64}))$`)

type route struct {
	name, kind, ref string
	action          string // what the pass has to name
	template        bool
}

const (
	kindBase = "/"
	uploads  = "blobs/uploads"

	uploadsDir = ".uploads" // Zot's, in a repository's directory: a file for each open upload, named as in its address
)

// parse answers the route of a request. ok is false for everything that is not the distribution API.
func parse(method, path string) (r route, ok bool) {
	read := method == http.MethodGet || method == http.MethodHead
	switch path {
	case "/v2", "/v2/":
		return route{kind: kindBase}, read
	case "/v2/_catalog":
		return route{action: "pull"}, method == http.MethodGet // the empty name, which only the portal's pass can have
	}
	m := routeRe.FindStringSubmatch(path)
	if m == nil || len(m[1]) > 255 {
		return r, false
	}
	r.name = m[1]
	for i := 2; i < len(m); i += 2 {
		if m[i] != "" {
			r.kind, r.ref = m[i], m[i+1]
		}
	}
	// As Zot reads a method (pkg/api/bearer_auth.go, requestedBearerResourceAction).
	r.action = "pull"
	switch method {
	case http.MethodGet, http.MethodHead:
		ok = r.kind != uploads || r.ref != ""
	case http.MethodPut:
		r.action, ok = "push", r.kind == "manifests" || r.kind == uploads && r.ref != ""
	case http.MethodPatch:
		r.action, ok = "push", r.kind == uploads && r.ref != ""
	case http.MethodPost:
		r.action, ok = "push", r.kind == uploads && r.ref == ""
	case http.MethodDelete:
		r.action, ok = "delete", r.kind == "manifests" || r.kind == uploads && r.ref != ""
	}
	return r, ok
}

func (f *Front) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w = steady{w, http.NewResponseController(w)}
	if r.URL.Path == "/token" {
		f.token(w, r)
		return
	}
	rt, known := parse(r.Method, r.URL.Path)
	p, token := readPass(f.PassKey, f.Host, r.Header.Get("Authorization"), time.Now())
	if p == nil {
		// Only this error makes containerd before 1.7.28 drop a pass that is over and ask for a new one.
		if scheme, _, _ := strings.Cut(r.Header.Get("Authorization"), " "); strings.EqualFold(scheme, "bearer") {
			f.challenge(w, rt, `,error="invalid_token"`)
			return
		}
		f.challenge(w, rt)
		return
	}
	portal := p.Portal.Kind == kindPortal
	switch {
	case r.URL.Path == registry.ImageReportPath:
		f.imageReport(w, r, p)
		return
	case r.URL.Path == "/mirror/egress" && r.Method == http.MethodGet && portal:
		f.mirrorEgress(w, r)
		return
	case r.URL.Path == "/mirror/check" && r.Method == http.MethodPost && portal:
		f.checkMirror(w, r)
		return
	case r.URL.Path == "/usage" && r.Method == http.MethodGet && portal:
		f.usage(w)
		return
	case r.URL.Path == "/activity" && r.Method == http.MethodGet && portal:
		if r.URL.Query().Has("check") {
			// A worker checks the generation without advancing the poll or
			// transferring the same notes again for every batch of tags.
			f.activity.mu.Lock()
			seen := f.activity.sent.Seen
			f.activity.mu.Unlock()
			answer(w, http.StatusOK, map[string]any{"seen": seen, "signatureAliases": true})
			return
		}
		f.activity.send(w, r.URL.Query().Get("ack"))
		return
	case r.URL.Path == "/usage" || r.URL.Path == "/activity":
		f.challenge(w, route{})
		return
	case !known:
		refuse(w, http.StatusNotFound, "UNSUPPORTED", "this registry does not serve this path")
		return
	case rt.kind == kindBase:
		f.forward(w, r, token, rt, p.Portal.Kind, nil)
		return
	}
	id, rest, _ := strings.Cut(rt.name, "/")
	rt.template = id == "t"
	if rt.template {
		id, rest, _ = strings.Cut(rest, "/")
		if !registry.TemplateRepo(id, rt.name) {
			refuse(w, http.StatusNotFound, "NAME_UNKNOWN", "this is not a sandbox template repository")
			return
		}
		if !p.allowsTemplate(rt.action) {
			refuse(w, http.StatusForbidden, "DENIED", "this login may not perform this action on sandbox templates")
			return
		}
	} else if p.Portal.Kind == registry.KindSandbox {
		refuse(w, http.StatusForbidden, "DENIED", "this login may only pull sandbox templates")
		return
	}
	if !p.allows(rt.name, rt.action) || (!portal && (id == "" || id != p.Portal.Project)) {
		f.challenge(w, rt)
		return
	}
	if rt.action == "pull" {
		if !portal && p.Portal.Kind != registry.KindMirror && rt.kind == "manifests" && registry.ValidTag(rt.ref) && !strings.HasPrefix(rt.ref, registry.PinPrefix) && registry.MirrorName(id, rt.name, p.Portal.Mirrors) != "" {
			if !f.resolveMirror(w, r, rt, token) {
				return
			}
		}
		f.forward(w, r, token, rt, p.Portal.Kind, nil)
		return
	}
	if rt.action == "push" {
		if why := notYours(p, rt, rest); why != "" {
			refuse(w, http.StatusForbidden, "DENIED", why)
			return
		}
	}
	ctx, cancel := context.WithTimeout(r.Context(), registry.WritePhaseTimeout)
	defer cancel()
	if rt.kind == "manifests" {
		if rt.action == "delete" && !portal {
			f.challenge(w, rt)
			return
		}
		if r.ContentLength != 0 {
			size := r.ContentLength
			if size < 0 || size > maxManifest {
				size = maxManifest
			}
			used, limit := &f.manifestBytes, int64(manifestRoom)
			if portal {
				used, limit = &f.pinBytes, pinRoom
			}
			defer used.Add(-size)
			if used.Add(size) > limit {
				busy(w, "too many manifests are waiting, try again")
				return
			}
		}
		if portal {
			r = r.WithContext(r.Context())
			if _, ok := readManifest(w, r, nil); ok {
				f.writeManifest(ctx, w, r, token, rt, p, nil)
			}
			return
		}
	}
	if rt.action == "push" && !portal {
		f.upload(ctx, w, r, token, rt, p, id)
		return
	}
	f.forward(w, r, token, rt, p.Portal.Kind, nil)
}

// notYours is why a pass that may push here may not write this all the same: the path or the tag is the portal's, or
// the pass is a build's and names another tag.
func notYours(p *pass, rt route, rest string) string {
	if p.Portal.Kind == kindPortal {
		return ""
	}
	mirror := registry.MirrorName(p.Portal.Project, rt.name, p.Portal.Mirrors) != ""
	if mirror != (p.Portal.Kind == registry.KindMirror) {
		return "only the mirror worker may push to a mirror"
	}
	if p.Portal.Kind != kindBuild && strings.HasPrefix(rest+"/", functionsPath) {
		return "images in " + functionsPath + " are written by the platform's builds only"
	}
	if rt.kind != "manifests" {
		return ""
	}
	if (p.Portal.Kind == kindBuild || p.Portal.Tag != "") && rt.ref != p.Portal.Tag {
		return "this login may write one tag only: " + p.Portal.Tag
	}
	if strings.HasPrefix(rt.ref, pinPrefix) && rt.ref != p.Portal.Tag {
		return "tags that begin with " + pinPrefix + " are the platform's: they keep the images of deployments"
	}
	return ""
}

// upload lets a write pass as far as the quota and the volume have room for it. What the portal writes itself (the
// second tag of an image a deployment needs) always passes: it adds no data, and without it the clean-up could take a
// running image.
func (f *Front) upload(ctx context.Context, w http.ResponseWriter, r *http.Request, token string, rt route, p *pass, id string) {
	r = r.WithContext(r.Context()) // a copy: the server looks at its own to see whether the client still sends
	manifest := rt.kind == "manifests"
	var body []byte
	buffered := false
	select {
	case <-f.ledger.measured:
	default:
		// Even before the first count, read to EOF so a disconnect cancels
		// the wait. Charge the exact length once the count is available.
		if manifest {
			body, buffered = readManifest(w, r, nil)
			if !buffered {
				return
			}
		}
		select {
		case <-f.ledger.measured:
		case <-ctx.Done():
			busy(w, "the registry has just started and is still counting what is stored, try again")
			return
		}
	}
	if manifest && rt.template {
		if !buffered {
			body, buffered = readManifest(w, r, nil)
			if !buffered {
				return
			}
		}
		unlock := f.lockManifest(ctx, w, rt, id)
		if unlock == nil {
			return
		}
		defer unlock()
		// An existing tag needs no space. Keep the lock through any new write.
		if !f.checkTemplateTag(ctx, w, r.URL.Path, token, rt, body) {
			return
		}
	} else if !manifest {
		free, err := f.ledger.place(ctx, id)
		if err != nil {
			busy(w, "too many uploads of this project are running, try again")
			return
		}
		defer free()
	}

	// What it costs is known before anything is sent, but for the length of a body that does not say it.
	var running write
	_, _, share := f.ledger.space()
	floor := runFree
	if (rt.kind == "manifests" || rt.ref == "") && !f.ledger.pushing(id, rt.name) {
		floor = openFree // it begins a push. One that runs may go on: Docker opens an upload for each layer, and one at the end
	}
	length := min(r.ContentLength, 1<<60) // sums of it stay numbers
	switch {
	case rt.kind == uploads && rt.ref == "":
		// One request that opens an upload and brings the layer as well would write a file whose name nobody here knows.
		// So it is an ordinary opening: the specification has the client go on with a PUT.
		r.Body, r.ContentLength, length = http.NoBody, 0, 0
		running.charged = makes(rt.name)
		if share >= openFree { // below it a push has the hour it began with
			running.opens = rt.name
		}
	case rt.kind == "manifests":
		running.charged = makes(rt.name)
	default:
		running.file = filepath.Join(f.Storage, rt.name, uploadsDir, rt.ref)
		if r.Method == http.MethodPut { // the layer goes to a directory that may be new
			running.charged = entryBytes
		}
	}
	if share < floor {
		f.Log.Warn("registry-front: the volume is almost full, a write is refused", "project", id, "free", share)
		refuse(w, http.StatusForbidden, "DENIED", volumeSentence)
		return
	}
	made := running.charged
	running.charged, running.left = made+max(length, 0), max(length, 0)
	quota := p.Portal.QuotaBytes
	switch used, err := f.ledger.begin(id, &running, quota); {
	case errors.Is(err, errBusy):
		busy(w, "another request still writes to this upload, try again")
		return
	case errors.Is(err, errGone): // Zot's answer
		refuse(w, http.StatusNotFound, "BLOB_UPLOAD_UNKNOWN", "blob upload unknown to registry")
		return
	case err != nil:
		f.Log.Info("registry-front: quota reached", "project", id, "used", used, "quota", quota, "length", length)
		why := quotaSentence(used, quota)
		if length > 0 && made < quota-used { // there is room, but not for this one
			why = lengthSentence(length, used, quota)
		}
		refuse(w, http.StatusForbidden, "DENIED", why)
		return
	}
	m := &meter{ReadCloser: r.Body, ctl: http.NewResponseController(w), take: func(n int) string {
		if _, _, share := f.ledger.space(); share < runFree {
			f.Log.Warn("registry-front: the volume is full, a running upload is cut", "project", id, "free", share)
			return volumeSentence
		}
		if used, ok := f.ledger.take(id, &running, int64(n), quota); !ok {
			f.Log.Info("registry-front: quota reached, a running upload is cut", "project", id, "used", used, "quota", quota)
			return quotaSentence(used, quota)
		}
		return ""
	}}
	defer func() { // also when the client is gone, which is a panic
		if manifest && !m.connected.Load() {
			running.left = running.charged // nothing reached Zot, not even the repository
		}
		f.ledger.end(id, &running, m.answered)
	}()
	if manifest {
		if !buffered {
			if _, ok := readManifest(w, r, m); !ok {
				return
			}
		}
		running.left = 0
		f.writeManifest(ctx, w, r, token, rt, p, m)
		return
	}
	r.Body = m
	f.forward(w, r, token, rt, p.Portal.Kind, m)
}

// HTTP/1.1 only watches for a disconnect once the handler has read the body.
// Neither a slow client nor a queued writer should hold the repository.
func readManifest(w http.ResponseWriter, r *http.Request, m *meter) ([]byte, bool) {
	if r.ContentLength == 0 {
		return nil, true
	}
	if m == nil {
		m = &meter{ReadCloser: r.Body, ctl: http.NewResponseController(w)}
	}
	var data []byte
	var err error
	if r.ContentLength < 0 {
		data, err = io.ReadAll(io.LimitReader(m, maxManifest+1))
	} else if r.ContentLength <= maxManifest {
		data = make([]byte, r.ContentLength)
		_, err = io.ReadFull(m, data)
	}
	_ = m.ctl.SetReadDeadline(time.Time{})
	switch {
	case r.ContentLength > maxManifest || len(data) > maxManifest:
		refuse(w, http.StatusRequestEntityTooLarge, "MANIFEST_INVALID", "a manifest may be at most 4 MiB")
	case errors.Is(err, errRefused):
		refuse(w, http.StatusForbidden, "DENIED", *m.refused.Load())
	case err != nil:
		refuse(w, http.StatusBadGateway, "UNKNOWN", "could not read the manifest, try again")
	default:
		r.Body = io.NopCloser(bytes.NewReader(data))
		r.ContentLength, r.TransferEncoding = int64(len(data)), nil
		return data, true
	}
	return nil, false
}

// A portal pin has 20 seconds for the whole request.
var manifestWait = 15 * time.Second

// lockManifest takes the repository and, for a customer write, a project upload place.
func (f *Front) lockManifest(ctx context.Context, w http.ResponseWriter, rt route, id string) func() {
	var stopWaiting context.CancelFunc
	for ctx.Err() == nil {
		var free func()
		if id != "" { // the portal's pin and delete need no project place
			var err error
			free, err = f.ledger.place(ctx, id)
			if err != nil {
				busy(w, "too many uploads of this project are running, try again")
				return nil
			}
			if !rt.template { // templates check space after checking the tag
				// Quota is reserved, but the volume can fill while a layer runs.
				_, _, share := f.ledger.space()
				if share < runFree || share < openFree && !f.ledger.pushing(id, rt.name) {
					free()
					refuse(w, http.StatusForbidden, "DENIED", volumeSentence)
					return nil
				}
			}
		}
		unlock, wait := f.activity.tryLock(rt.name)
		if unlock != nil {
			release := func() {
				unlock()
				if free != nil {
					free()
				}
			}
			if ctx.Err() == nil { // the lock can become available just as the wait expires
				return release
			}
			release()
			break
		}
		if free != nil {
			free()
		}
		if stopWaiting == nil { // one deadline from the first conflict, including the next project place
			ctx, stopWaiting = context.WithTimeout(ctx, manifestWait)
			defer stopWaiting()
		}
		select {
		case <-wait:
		case <-ctx.Done():
		}
	}
	busy(w, "another manifest write is still running, try again")
	return nil
}

func (f *Front) writeManifest(ctx context.Context, w http.ResponseWriter, r *http.Request, token string, rt route, p *pass, m *meter) {
	if m == nil || !rt.template { // a template push already holds the lock
		id := ""
		if m != nil {
			id = p.Portal.Project
		}
		unlock := f.lockManifest(ctx, w, rt, id)
		if unlock == nil {
			return
		}
		defer unlock()
	}
	if rt.action == "delete" {
		if code := f.checkDelete(w, r, rt, token); code != 0 {
			w.WriteHeader(code)
			return
		}
	}
	if r.Context().Err() != nil {
		return
	}
	// A client can leave after Zot has the body. Wait for the write's
	// answer (and note it) before letting another writer in.
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), registry.WritePhaseTimeout)
	defer cancel()
	if m != nil {
		writeCtx = httptrace.WithClientTrace(writeCtx, &httptrace.ClientTrace{
			GotConn: func(httptrace.GotConnInfo) { m.connected.Store(true) },
		})
	}
	f.forward(w, r.WithContext(writeCtx), token, rt, p.Portal.Kind, m)
}

// checkTemplateTag runs under the repository's write lock, held until Zot answers the PUT.
func (f *Front) checkTemplateTag(ctx context.Context, w http.ResponseWriter, path, token string, rt route, body []byte) bool {
	ctx, cancel := context.WithTimeout(ctx, manifestWait)
	defer cancel()
	u := url.URL{Scheme: f.zot.Scheme, Host: f.zot.Host, Path: path}
	q, err := http.NewRequestWithContext(ctx, http.MethodHead, u.String(), nil)
	if err == nil {
		q.Host = f.Host
		q.Header.Set("Authorization", "Bearer "+token)
		q.Header.Set("Accept", "application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json, "+
			"application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.list.v2+json")
		res, err := f.transport.RoundTrip(q)
		if err == nil {
			defer func() { _ = res.Body.Close() }()
			if res.StatusCode == http.StatusNotFound {
				return true
			}
			old := res.Header.Get("Docker-Content-Digest")
			if res.StatusCode == http.StatusOK && manifestDigest.MatchString(old) {
				if old == fmt.Sprintf("sha256:%x", sha256.Sum256(body)) {
					f.activity.record(rt, old)
					w.Header().Set("Docker-Content-Digest", old)
					w.Header().Set("Location", strings.TrimSuffix(path, rt.ref)+old)
					w.Header().Set("Docker-Distribution-Api-Version", "registry/2.0")
					w.WriteHeader(http.StatusCreated)
					return false
				}
				refuse(w, http.StatusConflict, "MANIFEST_INVALID", "an existing sandbox template tag cannot be overwritten")
				return false
			}
		}
	}
	refuse(w, http.StatusBadGateway, "UNKNOWN", "could not check the sandbox template tag, try again")
	return false
}

// Docker prints the sentence of a 4xx, and of a 5xx the status only, so a full volume is not a 507.
const volumeSentence = "the registry's storage is almost full: nothing can be pushed until its operator makes room or the hourly clean-up does. Images can be pulled"

const deleteSentence = " GiB, running uploads included. Delete images; space of deleted images and broken uploads comes back within about an hour"

func quotaSentence(used, quota int64) string {
	return "registry quota reached: " + inGiB(used) + " of " + strings.TrimSuffix(inGiB(quota), ".0") + deleteSentence
}

// lengthSentence is for an upload that says how long it is. It begins as quotaSentence does: builds look for that.
func lengthSentence(length, used, quota int64) string {
	size := inGiB(length) + " GiB"
	if length < 1<<30 {
		size = strconv.FormatInt((length+1<<20-1)>>20, 10) + " MiB"
	}
	return "registry quota reached: an upload of " + size + " does not fit beside " + inGiB(used) + " of " +
		strings.TrimSuffix(inGiB(quota), ".0") + deleteSentence
}

func inGiB(n int64) string { return strconv.FormatFloat(float64(n)/(1<<30), 'f', 1, 64) }

// meter is the body of an upload on its way to Zot. A byte that is refused is not passed on, so Zot never finishes that
// upload.
type meter struct {
	io.ReadCloser
	ctl     *http.ResponseController
	take    func(n int) string // counts n bytes, or says why not
	refused atomic.Pointer[string]

	connected atomic.Bool // a buffered manifest may have reached Zot, even without an answer
	answered  bool        // by Zot, in whatever way
}

var errRefused = errors.New("upload refused")

func (m *meter) Read(b []byte) (int, error) {
	_ = m.ctl.SetReadDeadline(time.Now().Add(stall)) // a client that hangs would hold the project's place
	n, err := m.ReadCloser.Read(b)
	if n > 0 && m.take != nil {
		if why := m.take(n); why != "" {
			m.refused.Store(&why)
			return 0, errRefused
		}
	}
	if err != nil { // Zot may work on a large layer for longer than a client may stall
		_ = m.ctl.SetReadDeadline(time.Time{})
	}
	return n, err
}

// steady ends the answer to a client that takes no byte of it for the stall time.
type steady struct {
	http.ResponseWriter
	ctl *http.ResponseController
}

func (s steady) Unwrap() http.ResponseWriter { return s.ResponseWriter }

func (s steady) WriteHeader(code int) {
	_ = s.ctl.SetWriteDeadline(time.Now().Add(stall))
	s.ResponseWriter.WriteHeader(code)
}

func (s steady) Write(b []byte) (int, error) {
	_ = s.ctl.SetWriteDeadline(time.Now().Add(stall))
	return s.ResponseWriter.Write(b)
}

// query is what a client may say behind the question mark. `mount` and `from` are left out: the upload is an ordinary
// one, and Zot is never asked for another repository's layer. So is `tag`, with which Zot 2.1.24 takes tags beside a
// digest: only the tag in the path is checked. A POST has no `digest` either (upload has the reason).
var query = []string{"digest", "digest-algorithm", "n", "last", "artifactType"}

// forward hands the request to Zot: the path that was read, the queries above, and the pass that was checked.
func (f *Front) forward(w http.ResponseWriter, r *http.Request, token string, rt route, kind string, m *meter) {
	manifest := rt.kind == "manifests"
	(&httputil.ReverseProxy{Transport: f.transport, Rewrite: func(pr *httputil.ProxyRequest) {
		in, out := pr.In.URL.Query(), url.Values{}
		if !(rt.template && manifest && rt.action == "push") { // the template tag check uses the canonical SHA-256 of the body
			for _, k := range query {
				if in.Has(k) && (k != "digest" || pr.In.Method != http.MethodPost) {
					out.Set(k, in.Get(k))
				}
			}
		}
		pr.Out.URL = &url.URL{Scheme: f.zot.Scheme, Host: f.zot.Host, Path: pr.In.URL.Path, RawQuery: out.Encode()}
		pr.Out.Host = f.Host
		pr.Out.Header.Set("Authorization", "Bearer "+token)
		pr.Out.Header.Del("Cookie")
		if manifest && rt.action == "delete" {
			pr.Out.Header.Del("If-Match")
			pr.Out.Header.Del("Seen")
			pr.Out.Header.Del("Not-Pulled")
		}
	}, ModifyResponse: func(res *http.Response) error {
		if manifest && res.StatusCode >= 200 && res.StatusCode < 300 &&
			(rt.action == "push" || rt.action == "pull" && kind != kindPortal && kind != "mirror") {
			f.activity.record(rt, res.Header.Get("Docker-Content-Digest"))
		}
		if m != nil {
			m.answered = true
		}
		return nil
	}, ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
		if m != nil {
			if why := m.refused.Load(); why != nil {
				refuse(w, http.StatusForbidden, "DENIED", *why)
				return
			}
		}
		if manifest && rt.action == "push" { // Zot may have written it without answering
			f.activity.record(rt, "")
		}
		if r.Context().Err() == nil {
			f.Log.Error("registry-front: Zot did not answer", "method", r.Method, "path", r.URL.Path, "err", err)
		}
		refuse(w, http.StatusBadGateway, "UNKNOWN", "the registry does not answer, try again")
	}, ErrorLog: slog.NewLogLogger(f.Log.Handler(), slog.LevelDebug)}).ServeHTTP(w, r)
}

func (f *Front) usage(w http.ResponseWriter) {
	u, ok := f.ledger.usage()
	if !ok {
		busy(w, "nothing is measured yet, try again")
		return
	}
	answer(w, http.StatusOK, u)
}

// ---- logins ------------------------------------------------------------------------------------

const badLogin = "unknown, revoked or expired registry token"

var (
	tokenRe    = regexp.MustCompile(`^pcr_[0-9a-f]{40}$`)
	functionRe = regexp.MustCompile(`^fn\.fn-[0-9a-f]{16}$`)
	sandboxRe  = regexp.MustCompile(`^sbx-[a-z0-9]{1,40}$`)
	derivedRe  = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
)

// token hands a login to the portal and its answer back. The portal decides alone. Here a login that can be none is
// refused before anybody is asked, and at most tokenRequests are open to the portal at once: the others wait. Nothing
// counts per client address: one address often stands for a whole network, and a limit on it would lock its other users
// out.
func (f *Front) token(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet { // containerd asks with POST first and falls back
		w.Header().Set("Allow", http.MethodGet)
		refuse(w, http.StatusMethodNotAllowed, "UNSUPPORTED", "ask with GET")
		return
	}
	user, secret, _ := r.BasicAuth()
	_, _, cluster := registry.ClusterLogin(user, secret)
	if !cluster && !tokenRe.MatchString(secret) && !((functionRe.MatchString(user) || sandboxRe.MatchString(user)) && derivedRe.MatchString(secret)) {
		w.Header().Set("WWW-Authenticate", `Basic realm="registry"`)
		refuse(w, http.StatusUnauthorized, "UNAUTHORIZED", badLogin)
		return
	}
	const down = "the registry's token service is not available, try again"
	ctx, cancel := context.WithTimeout(r.Context(), tokenWait)
	defer cancel()
	select {
	case f.asking <- struct{}{}:
		defer func() { <-f.asking }()
	case <-ctx.Done():
		busy(w, down)
		return
	}
	q := url.Values{"service": {f.Host}, "scope": r.URL.Query()["scope"]}
	ask, err := http.NewRequestWithContext(r.Context(), http.MethodGet, strings.TrimSuffix(f.PortalURL, "/")+TokenRoute+"?"+q.Encode(), nil)
	if err != nil {
		busy(w, down)
		return
	}
	ask.SetBasicAuth(user, secret)
	res, err := f.portal.Do(ask)
	if err != nil {
		if r.Context().Err() == nil {
			f.Log.Error("registry-front: the portal did not answer", "err", err)
		}
		busy(w, down)
		return
	}
	defer func() { _ = res.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	switch res.StatusCode {
	case http.StatusOK, http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden:
		if err != nil || !json.Valid(body) {
			break
		}
		if v := res.Header.Get("WWW-Authenticate"); v != "" {
			w.Header().Set("WWW-Authenticate", v)
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(res.StatusCode)
		_, _ = io.Copy(w, bytes.NewReader(body))
		return
	}
	f.Log.Error("registry-front: the portal's token service failed", "status", res.StatusCode, "err", err)
	busy(w, down)
}

// challenge is the 401 that sends a client to /token, with the scope it needs when the path names a repository, and more
// parameters behind it.
func (f *Front) challenge(w http.ResponseWriter, rt route, more ...string) {
	v := fmt.Sprintf(`Bearer realm="https://%s/token",service="%s"`, f.Host, f.Host)
	if rt.name != "" {
		actions := rt.action
		if actions == "push" {
			actions = "pull,push"
		}
		v += fmt.Sprintf(`,scope="repository:%s:%s"`, rt.name, actions)
	}
	w.Header().Set("WWW-Authenticate", v+strings.Join(more, ""))
	refuse(w, http.StatusUnauthorized, "UNAUTHORIZED", "authentication required")
}

// refuse answers an error in the form of the distribution API.
func refuse(w http.ResponseWriter, status int, code, message string) {
	answer(w, status, map[string]any{"errors": []any{map[string]any{"code": code, "message": message}}})
}

// busy is a 503 that a client may try again.
func busy(w http.ResponseWriter, message string) {
	w.Header().Set("Retry-After", "5")
	refuse(w, http.StatusServiceUnavailable, "UNAVAILABLE", message)
}

func answer(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Docker-Distribution-Api-Version", "registry/2.0")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
