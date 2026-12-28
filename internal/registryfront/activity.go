package registryfront

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"net/http"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/mutex-solutions/proxcloud/internal/cloud/registry"
)

// A tag means a push. A pull names the digest, whether asked for by tag or by digest.
// The portal dates both at collection, on its own clock.
type note struct {
	Repository string `json:"repository"`
	Tag        string `json:"tag,omitempty"`
	Digest     string `json:"digest"`
}

type batch struct {
	Seen  string `json:"seen"` // <start>.<poll>, also the acknowledgment
	Over  bool   `json:"over"` // history has a gap
	Notes []note `json:"notes"`
}

type reference struct{ repository, ref string }

type activity struct {
	mu     sync.Mutex
	start  string
	poll   uint64
	limit  int // sent and next together
	sent   batch
	next   batch
	index  map[reference]int // into next.Notes, by tag for a push, digest for a pull
	writes map[string]chan struct{}

	sending sync.Mutex // only one reply in flight; never held by a push or pull
}

func newActivity() *activity {
	return &activity{start: rand.Text(), limit: 100_000, writes: make(map[string]chan struct{})}
}

// tryLock either takes the repository or returns a channel closed by its
// current writer. A waiter can give back its upload place before it waits.
func (a *activity) tryLock(repository string) (unlock func(), wait <-chan struct{}) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if done := a.writes[repository]; done != nil {
		return nil, done
	}
	done := make(chan struct{})
	a.writes[repository] = done
	return func() {
		a.mu.Lock()
		delete(a.writes, repository)
		close(done)
		a.mu.Unlock()
	}, nil
}

var manifestDigest = regexp.MustCompile(`^` + digestPattern + `$`)

func (a *activity) record(rt route, digest string) {
	var tag string
	if rt.action == "push" {
		if strings.Contains(rt.ref, ":") { // a manifest written by digest has no tag
			return
		}
		tag = rt.ref
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	i, exists := a.index[reference{rt.name, cmp.Or(tag, digest)}]
	if exists && a.next.Notes[i].Digest == digest {
		return
	}
	full := len(a.sent.Notes)+len(a.next.Notes) >= a.limit
	if !exists && full || len(digest) > 255 || !manifestDigest.MatchString(digest) {
		a.next.Over = true
		return
	}
	if exists {
		a.next.Notes[i].Digest = strings.Clone(digest)
		return
	}
	// Do not retain a whole request URI or header line for a short name.
	n := note{strings.Clone(rt.name), strings.Clone(tag), strings.Clone(digest)}
	if a.index == nil {
		a.index = make(map[reference]int)
	}
	a.index[reference{n.Repository, cmp.Or(n.Tag, n.Digest)}] = len(a.next.Notes)
	a.next.Notes = append(a.next.Notes, n)
}

// GET /activity?ack=<seen>. An absent, repeated or old ack resends the same
// immutable batch. Even the first poll after a restart has a different seen.
func (a *activity) send(w http.ResponseWriter, ack string) {
	if !a.sending.TryLock() {
		busy(w, "another poll is in progress, try again")
		return
	}
	defer a.sending.Unlock()
	a.mu.Lock()
	if a.sent.Seen == "" || ack == a.sent.Seen {
		a.poll++
		a.sent, a.next, a.index = a.next, batch{}, nil
		a.sent.Seen = a.start + "." + strconv.FormatUint(a.poll, 10)
	}
	a.mu.Unlock()
	answer(w, http.StatusOK, a.sent)
}

// checkDelete runs under the repository lock, held through the DELETE itself.
// A HEAD alone cannot detect an identical push or a move away and back.
func (f *Front) checkDelete(w http.ResponseWriter, r *http.Request, rt route, token string) int {
	match, polls, pulls := r.Header.Values("If-Match"), r.Header.Values("Seen"), r.Header.Values("Not-Pulled")
	if len(match)+len(polls)+len(pulls) == 0 {
		return 0 // the old portal's button and teardown path
	}
	if strings.Contains(rt.ref, ":") || len(match) != 1 || len(polls) != 1 || polls[0] == "" ||
		len(match[0]) > 255 || !manifestDigest.MatchString(match[0]) ||
		len(pulls) > 1 || len(pulls) == 1 && pulls[0] != "0" && pulls[0] != "1" {
		return http.StatusPreconditionFailed
	}
	var parts []manifestPart
	if len(pulls) == 1 && pulls[0] == "1" {
		parts = []manifestPart{{Digest: match[0]}}
	}
	subject := registry.SignatureSubject(rt.ref)
	unchanged := func() bool {
		a := f.activity
		a.mu.Lock()
		defer a.mu.Unlock()
		if polls[0] != a.sent.Seen {
			w.Header().Set("Stale-Seen", "1")
			return false
		}
		_, pushed := a.index[reference{rt.name, rt.ref}]
		if a.next.Over || pushed {
			return false
		}
		// The portal checked the subject's last tag at the poll. A new alias
		// or pin after that poll must keep the signature with the image.
		if subject != "" {
			for _, n := range a.next.Notes {
				if n.Repository == rt.name && n.Tag != "" && n.Digest == subject {
					return false
				}
			}
		}
		for _, part := range parts {
			if _, pulled := a.index[reference{rt.name, part.Digest}]; pulled {
				return false
			}
		}
		return true
	}
	if !unchanged() {
		return http.StatusPreconditionFailed
	}
	ctx, cancel := context.WithTimeout(r.Context(), stall)
	defer cancel()
	q, err := http.NewRequestWithContext(ctx, http.MethodHead, f.zot.Scheme+"://"+f.zot.Host+r.URL.Path, nil)
	if err != nil {
		return http.StatusBadGateway
	}
	q.Host = f.Host
	q.Header.Set("Authorization", "Bearer "+token)
	q.Header.Set("Accept", r.Header.Get("Accept"))
	res, err := f.transport.RoundTrip(q)
	if err != nil {
		return http.StatusBadGateway
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		if res.StatusCode == http.StatusNotFound {
			return http.StatusNotFound
		}
		return http.StatusBadGateway
	}
	if match[0] != res.Header.Get("Docker-Content-Digest") {
		return http.StatusPreconditionFailed
	}
	// Only Not-Pulled needs the parts. Read indexes by digest, never on a
	// customer's pull. As in the portal, do not decide on a partial tree.
	if len(parts) != 0 {
		parts[0].MediaType = res.Header.Get("Content-Type")
		parts = f.imageParts(q, parts[0])
		if parts == nil {
			return http.StatusPreconditionFailed
		}
	}
	// A poll, a pull or a gap may have occurred while Zot answered.
	if !unchanged() {
		return http.StatusPreconditionFailed
	}
	return 0
}

type manifestPart struct {
	Digest    string `json:"digest"`
	MediaType string `json:"mediaType"`
}

// imageParts includes the root and up to 100 parts at any depth, as in registryImage.
// An unknown type, a missing index or a limit leaves the tag in place.
func (f *Front) imageParts(head *http.Request, root manifestPart) []manifestPart {
	const maxParts, maxIndex = 100, 1 << 20
	parts := []manifestPart{root}
	for i := 0; i < len(parts); i++ {
		part := parts[i]
		if len(part.Digest) > 255 || !manifestDigest.MatchString(part.Digest) {
			return nil
		}
		switch part.MediaType {
		case "application/vnd.oci.image.manifest.v1+json", "application/vnd.docker.distribution.manifest.v2+json":
			continue
		case "application/vnd.oci.image.index.v1+json", "application/vnd.docker.distribution.manifest.list.v2+json":
		default:
			return nil
		}
		q := head.Clone(head.Context())
		q.Method = http.MethodGet
		q.URL.Path = path.Dir(q.URL.Path) + "/" + part.Digest
		res, err := f.transport.RoundTrip(q)
		if err != nil {
			return nil
		}
		body, err := io.ReadAll(io.LimitReader(res.Body, maxIndex+1))
		_ = res.Body.Close()
		if err != nil || len(body) > maxIndex || res.StatusCode != http.StatusOK ||
			res.Header.Get("Docker-Content-Digest") != part.Digest || res.Header.Get("Content-Type") != part.MediaType {
			return nil
		}
		var index struct {
			Manifests []manifestPart `json:"manifests"`
		}
		if json.Unmarshal(body, &index) != nil || len(index.Manifests) == 0 || len(parts)+len(index.Manifests) > 1+maxParts {
			return nil
		}
		parts = append(parts, index.Manifests...)
	}
	return parts
}
