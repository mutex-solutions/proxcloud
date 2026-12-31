package registrymirror

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/registry"
)

const manifestLimit = 4 << 20

var digestRE = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

type descriptor struct {
	Digest   string
	Size     int64
	URLs     []string
	Platform struct{ OS, Architecture string }
}
type manifest struct {
	SchemaVersion     int
	MediaType         string
	Config            descriptor
	Manifests, Layers []descriptor
	raw               []byte
}

func sum(b []byte) string { return fmt.Sprintf("sha256:%x", sha256.Sum256(b)) }

func (j *copyJob) manifest(d descriptor) (manifest, int) {
	var m manifest
	if !digestRE.MatchString(d.Digest) || d.Size > manifestLimit || len(d.URLs) > 0 {
		return m, 502
	}
	res, status := j.read("GET", "manifests/"+d.Digest)
	if status != 200 {
		return m, status
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, manifestLimit+1))
	if err != nil || len(b) > manifestLimit || (d.Size >= 0 && int64(len(b)) != d.Size) || sum(b) != d.Digest || json.Unmarshal(b, &m) != nil || m.SchemaVersion != 2 {
		return m, 502
	}
	if m.MediaType == "" {
		m.MediaType, _, _ = strings.Cut(res.Header.Get("Content-Type"), ";")
	}
	if !strings.Contains(", "+accept+", ", ", "+m.MediaType+", ") {
		return m, 502
	}
	m.raw = b
	return m, 200
}

// Do not follow a Location with a signed write pass. Only the upload id
// returned by our own front is used to construct the next request.
func (j *copyJob) local(method, path, typ string, body io.Reader, size int64) (http.Header, int) {
	if time.Until(j.Expires) < 15*time.Second {
		if status := j.portal(nil); status != http.StatusOK {
			return nil, status
		}
	}
	req, err := http.NewRequestWithContext(j.ctx, method, "https://"+j.worker.host+"/v2/"+j.req.Repository+"/"+path, body)
	if err != nil {
		return nil, 503
	}
	req.Header.Set("Authorization", "Bearer "+j.Pass)
	req.Header.Set("Accept", accept)
	req.ContentLength = size
	if typ != "" {
		req.Header.Set("Content-Type", typ)
	}
	res, err := j.worker.trusted.Do(req)
	if err != nil {
		return nil, 503
	}
	defer res.Body.Close()
	return res.Header, res.StatusCode
}

func writeResult(code, expected int) int {
	if code == expected {
		return 200
	}
	if code == 403 {
		return 403
	}
	return 503
}

func (j *copyJob) blob(d descriptor, config bool) int {
	path := "blobs/" + d.Digest
	_, status := j.local("HEAD", path, "", nil, 0)
	if status == 200 && !config {
		return 200
	}
	if status != 200 && status != 404 {
		return 503
	}
	res, code := j.read("GET", path)
	if code != 200 {
		return code
	}
	defer res.Body.Close()
	if res.ContentLength >= 0 && res.ContentLength != d.Size {
		return 502
	}
	var body io.Reader = io.LimitReader(res.Body, d.Size+1)
	if config {
		b, err := io.ReadAll(body)
		var cfg struct{ OS, Architecture string }
		if err != nil || int64(len(b)) != d.Size || sum(b) != d.Digest || json.Unmarshal(b, &cfg) != nil || (registry.SignatureSubject(j.req.Tag) == "" && (cfg.OS != "linux" || cfg.Architecture != "amd64")) {
			return 502
		}
		if status == 200 {
			return 200
		}
		body = bytes.NewReader(b)
	}
	hdr, code := j.local("POST", "blobs/uploads/", "", nil, 0)
	if code != 202 {
		return writeResult(code, 202)
	}
	loc, err := url.Parse(hdr.Get("Location"))
	if err != nil {
		return 503
	}
	id, ok := strings.CutPrefix(loc.Path, "/v2/"+j.req.Repository+"/blobs/uploads/")
	if !ok || id == "" || strings.ContainsAny(id, "./?#% ") {
		return 503
	}
	hash := sha256.New()
	_, code = j.local("PUT", "blobs/uploads/"+id+"?digest="+url.QueryEscape(d.Digest), "application/octet-stream", io.TeeReader(body, hash), d.Size)
	if code != 201 {
		return writeResult(code, 201)
	}
	if fmt.Sprintf("sha256:%x", hash.Sum(nil)) != d.Digest {
		return 502
	}
	return 200
}

func (j *copyJob) setSource() {
	_, host, repo, _ := j.req.Parts()
	if host == "docker.io" {
		host = "registry-1.docker.io"
	}
	j.source = "https://" + host + "/v2/" + repo + "/"
}

func (j *copyJob) check() int {
	ctx, cancel := context.WithTimeout(j.ctx, 20*time.Second)
	defer cancel()
	j.ctx = ctx
	j.setSource()
	if status := j.portal(nil); status != http.StatusOK {
		return status
	}
	res, status := j.read("HEAD", "manifests/"+j.req.Tag)
	if status != 200 {
		return status
	}
	res.Body.Close()
	if j.Username != "" && j.auth == "" {
		return 401
	} // Public access alone does not validate a login.
	if !digestRE.MatchString(res.Header.Get("Docker-Content-Digest")) {
		return 502
	}
	return 200
}

func (j *copyJob) copy(previous stamp) int {
	j.setSource()
	path := "manifests/" + j.req.Tag
	status := previous.status
	if previous.version == j.Version && time.Now().Before(previous.until) {
		j.reused = true
		j.digest = previous.digest
	} else {
		var res *http.Response
		res, status = j.read("HEAD", path)
		if status == 200 {
			res.Body.Close()
			j.digest = res.Header.Get("Docker-Content-Digest")
		}
	}
	// A refusal leaves the cache alone. Only a missing tag needs the local
	// digest for checked removal; the front handles fallback on a refusal.
	if status != 200 && status != 404 {
		return status
	}
	local, code := j.local("HEAD", path, "", nil, 0)
	if code != 200 && code != 404 {
		return 503
	}
	if code == 200 {
		j.cachedDigest = local.Get("Docker-Content-Digest")
	}
	if status == 404 {
		return 404
	}
	if !digestRE.MatchString(j.digest) {
		return 502
	}
	if code == 200 && local.Get("Docker-Content-Digest") == j.digest {
		return 200
	}
	root, code := j.manifest(descriptor{Digest: j.digest, Size: -1})
	if code != 200 {
		return code
	}
	image := root
	child := ""
	budget := j.QuotaBytes - int64(len(root.raw))
	if len(root.Manifests) > 0 {
		for _, d := range root.Manifests {
			if d.Platform.OS == "linux" && d.Platform.Architecture == "amd64" && d.Size > 0 {
				image, code = j.manifest(d)
				if code != 200 {
					return code
				}
				child = d.Digest
				budget -= d.Size
				break
			}
		}
		if child == "" || len(image.Manifests) != 0 {
			return 502
		}
	}
	if image.Config.Size <= 0 || image.Config.Size > manifestLimit {
		return 502
	}
	blobs := append([]descriptor{image.Config}, image.Layers...)
	for _, d := range blobs {
		if len(d.URLs) > 0 || !digestRE.MatchString(d.Digest) || d.Size < 0 {
			return 502
		}
		if d.Size > budget {
			return 403
		}
		budget -= d.Size
	}
	for i, d := range blobs {
		if code := j.blob(d, i == 0); code != 200 {
			return code
		}
	}
	if child != "" {
		if code := j.putManifest(child, image); code != 200 {
			return code
		}
	}
	// The portal can start draining this mirror or rotate its login while
	// layers are in flight. Recheck before the only user-visible write,
	// even when the original pass still has several minutes left.
	if status := j.portal(nil); status != http.StatusOK {
		return status
	}
	return j.putManifest(j.req.Tag, root)
}

func (j *copyJob) putManifest(ref string, m manifest) int {
	hdr, code := j.local("PUT", "manifests/"+ref, m.MediaType, bytes.NewReader(m.raw), int64(len(m.raw)))
	if code != 201 {
		return writeResult(code, 201)
	}
	if hdr.Get("Docker-Content-Digest") != sum(m.raw) {
		return 502
	}
	return 200
}
