//go:build integration

package integration

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/registry"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/project"
)

type bigManifest struct {
	parts   []string
	subject string
}

// bigRegistry holds the repository pa/app in memory, as Zot does: an image inside another one cannot be deleted, what is
// attached stays when its subject goes, and /referrers/ reads every manifest that is left.
type bigRegistry struct {
	mu        sync.Mutex
	tags      map[string]string
	manifests map[string]bigManifest
	refuse    bool           // every login
	empty     bool           // it lists no repository
	fails     string         // the registry answers 500 for this tag
	asked     map[string]int // HEADs of a tag
	deleted   int            // manifests
	read      int            // manifests that /referrers/ had to read
	onDelete  func(deleted int)
	onRead    func(digest string) int // another status for a GET of a manifest, or 0

	onReferrers func() // at each question for what is attached
}

func bigDigest(kind, i int) string { return fmt.Sprintf("sha256:%032x%032x", kind, i) }

// newBigRegistry: n images with a tag each, of which every 50th is signed and every 100th is an index with a part.
func newBigRegistry(n int) *bigRegistry {
	b := &bigRegistry{tags: map[string]string{}, manifests: map[string]bigManifest{}, asked: map[string]int{}}
	for i := range n {
		image := bigManifest{}
		if i%100 == 0 {
			image.parts = []string{bigDigest(2, i)}
			b.manifests[bigDigest(2, i)] = bigManifest{}
		}
		if i%50 == 0 {
			b.manifests[bigDigest(3, i)] = bigManifest{subject: bigDigest(1, i)}
		}
		b.manifests[bigDigest(1, i)] = image
		b.tags[fmt.Sprintf("v%d", i)] = bigDigest(1, i)
	}
	return b
}

func (b *bigRegistry) RoundTrip(r *http.Request) (*http.Response, error) {
	if err := r.Context().Err(); err != nil {
		return nil, err
	}
	time.Sleep(2 * time.Millisecond)
	b.mu.Lock()
	defer b.mu.Unlock()
	answer := func(code int, v any) (*http.Response, error) {
		body, _ := json.Marshal(v)
		return &http.Response{StatusCode: code, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(string(body))), Request: r}, nil
	}
	var pass registry.Claims
	if parts := strings.Split(r.Header.Get("Authorization"), "."); len(parts) == 3 {
		raw, _ := base64.RawURLEncoding.DecodeString(parts[1])
		_ = json.Unmarshal(raw, &pass)
	}
	// A pass ends here two seconds after it was made, in place of five minutes.
	made := time.Unix(pass.Expires, 0).Add(-registry.PassLifetime)
	if b.refuse || time.Since(made) > 2*time.Second {
		return answer(http.StatusUnauthorized, nil)
	}
	const base = "/v2/pa/app/"
	kind, ref, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, base), "/")
	switch {
	case r.URL.Path == "/v2/_catalog" && b.empty:
		return answer(http.StatusOK, map[string]any{"repositories": []string{}})
	case r.URL.Path == "/v2/_catalog":
		return answer(http.StatusOK, map[string]any{"repositories": []string{"pa/app"}})
	case !strings.HasPrefix(r.URL.Path, base):
		return answer(http.StatusNotFound, nil)
	case kind == "tags":
		names := []string{}
		for tag := range b.tags {
			names = append(names, tag)
		}
		return answer(http.StatusOK, map[string]any{"name": "pa/app", "tags": names})
	case kind == "referrers":
		b.read += len(b.manifests)
		if b.onReferrers != nil {
			b.onReferrers()
		}
		list := []map[string]any{}
		for digest, m := range b.manifests {
			if m.subject == ref {
				list = append(list, map[string]any{"digest": digest})
			}
		}
		return answer(http.StatusOK, map[string]any{"manifests": list})
	case kind != "manifests":
		return answer(http.StatusNotFound, nil)
	}
	if b.fails != "" && ref == b.fails {
		return answer(http.StatusInternalServerError, nil)
	}
	digest, tagged := b.tags[ref]
	if !tagged {
		digest = ref
	}
	m, found := b.manifests[digest]
	if !found {
		return answer(http.StatusNotFound, nil)
	}
	if r.Method == http.MethodDelete {
		if tagged {
			delete(b.tags, ref)
			return answer(http.StatusAccepted, nil)
		}
		for _, other := range b.manifests {
			if slices.Contains(other.parts, digest) {
				return answer(http.StatusMethodNotAllowed, nil)
			}
		}
		for tag, d := range b.tags {
			if d == digest {
				delete(b.tags, tag)
			}
		}
		delete(b.manifests, digest)
		b.deleted++
		if b.onDelete != nil {
			b.onDelete(b.deleted)
		}
		return answer(http.StatusAccepted, nil)
	}
	if r.Method == http.MethodGet && b.onRead != nil {
		if code := b.onRead(digest); code != 0 {
			return answer(code, nil)
		}
	}
	if r.Method == http.MethodHead && tagged {
		b.asked[ref]++
	}
	parts := []map[string]any{}
	for _, part := range m.parts {
		parts = append(parts, map[string]any{"digest": part})
	}
	res, err := answer(http.StatusOK, map[string]any{"manifests": parts})
	res.Header.Set("Docker-Content-Digest", digest)
	res.Header.Set("Content-Type", ociImageType)
	if len(parts) > 0 {
		res.Header.Set("Content-Type", ociIndexType)
	}
	return res, err
}

func bigTeardown(t *testing.T, n int) (*regFixture, *bigRegistry, func() pgdoc.M) {
	t.Helper()
	f, b := newRegFixture(t), newBigRegistry(n)
	f.h.SetRegistryHTTPForTest(&http.Client{Transport: b})
	if _, err := f.db.C("project").SetByID(t.Context(), "pa", pgdoc.M{"status": project.StatusDeleteInProgress}, nil); err != nil {
		t.Fatal(err)
	}
	return f, b, func() pgdoc.M {
		t.Helper()
		var p pgdoc.M
		if _, err := f.db.C("project").Get(t.Context(), "pa", &p); err != nil {
			t.Fatal(err)
		}
		return p
	}
}

// The walk over a large registry takes longer than a pass holds, and what is attached is asked for only when the registry
// has little left to read for the answer.
func TestTeardownOfALargeRegistryEnds(t *testing.T) {
	const n = 3000
	f, b, read := bigTeardown(t, n)
	untagged := bigDigest(4, 1) // known from a pull alone
	b.manifests[untagged] = bigManifest{}
	b.manifests[bigDigest(3, n)] = bigManifest{subject: untagged}
	mustInsert(t, f.db, "registry_pulls", pgdoc.M{"_id": "reg/pa/app@" + untagged, "serviceId": "reg", "projectId": "pa", "repository": "pa/app", "digest": untagged, "lastPulledAt": time.Now()})
	started := time.Now()
	if err := f.h.TeardownProject(t.Context(), "pa"); err != nil {
		t.Fatal(err)
	}
	t.Logf("%d tags in %s, %d manifests read for /referrers/", n, time.Since(started), b.read)
	if len(b.tags) != 0 || len(b.manifests) != 0 || read()["status"] != project.StatusDeleted {
		t.Errorf("%d tags and %d manifests are left, the project is %v", len(b.tags), len(b.manifests), read()["status"])
	}
	if b.read > n*n/10 {
		t.Errorf("the registry read %d manifests to answer for %d images", b.read, n)
	}
	if left, err := f.db.C(registry.TeardownCleanups).Count(t.Context(), pgdoc.M{}); err != nil || left != 0 {
		t.Errorf("%d rows left: %v", left, err)
	}
}

// The time limit of the deletion job cuts a sweep. The next one goes on with what is left, also with what was attached to
// the images that are gone, and the usage job leaves that work to it.
func TestTeardownOfALargeRegistryGoesOn(t *testing.T) {
	const n, cut = 1000, 400
	f, b, read := bigTeardown(t, n)
	sweep, cancel := context.WithCancel(t.Context())
	defer cancel()
	b.onDelete = func(deleted int) {
		if deleted == cut {
			cancel()
		}
	}
	if err := f.h.TeardownProject(sweep, "pa"); err == nil {
		t.Fatal("a sweep that was cut ended")
	}
	if b.deleted < cut || len(b.tags) == 0 || read()["status"] != project.StatusDeleteInProgress {
		t.Fatalf("after the cut: %d deleted, %d tags left, the project is %v", b.deleted, len(b.tags), read()["status"])
	}
	rows := func() int64 {
		t.Helper()
		left, err := f.db.C(registry.TeardownCleanups).Count(t.Context(), pgdoc.M{"projectId": "pa"})
		if err != nil {
			t.Fatal(err)
		}
		return left
	}
	before := rows()
	f.h.SyncRegistryUsage(t.Context())
	if after := rows(); before == 0 || after != before {
		t.Errorf("%d rows for the next sweep, %d after the usage job", before, after)
	}
	if err := f.h.TeardownProject(t.Context(), "pa"); err != nil {
		t.Fatal(err)
	}
	again := 0
	for _, times := range b.asked {
		if times > 1 {
			again++
		}
	}
	if again > 8 { // those that were open at the cut
		t.Errorf("%d tags were read again", again)
	}
	if len(b.manifests) != 0 || read()["status"] != project.StatusDeleted {
		t.Errorf("%d manifests are left, the project is %v", len(b.manifests), read()["status"])
	}
}

// A 401 that no new pass helps against is shown to the operator with its cause, and is gone once the registry answers.
func TestTeardownShowsARefusedRegistryLogin(t *testing.T) {
	f, b, read := bigTeardown(t, 3)
	b.refuse = true
	if err := f.h.TeardownProject(t.Context(), "pa"); err == nil || !strings.Contains(err.Error(), "compare its key") {
		t.Fatalf("a registry that refuses the platform: %v", err)
	}
	if p := read(); p["status"] != project.StatusDeleteInProgress || !strings.Contains(fmt.Sprint(p["provisionFailures"]), "compare its key") {
		t.Errorf("the project shows %v", p)
	}
	b.refuse = false
	if err := f.h.TeardownProject(t.Context(), "pa"); err != nil {
		t.Fatal(err)
	}
	if p := read(); p["status"] != project.StatusDeleted || p["provisionFailures"] != nil {
		t.Errorf("the project shows %v", p)
	}
}

// deleting puts project pa into its deletion. stopped is how long ago it left ENABLED. No right to push is on record, as
// after an older version.
func (s *siteRegistry) deleting(stopped time.Duration) {
	s.t.Helper()
	if _, err := s.db.C("project").SetByID(s.t.Context(), "pa", pgdoc.M{"status": project.StatusDeleteInProgress, "billingStoppedAt": time.Now().Add(-stopped)}, []string{"registryPushesUntil"}); err != nil {
		s.t.Error(err)
	}
}

// deleted checks that the deletion ended and left none of these in repo.
func (s *siteRegistry) deleted(repo string, digests ...string) {
	s.t.Helper()
	var p pgdoc.M
	if _, err := s.db.C("project").Get(s.t.Context(), "pa", &p); err != nil || p["status"] != project.StatusDeleted {
		s.t.Errorf("the project is %v (%v)", p["status"], err)
	}
	for i, digest := range digests {
		if s.there(repo, digest) {
			s.t.Errorf("%s: number %d is still there", repo, i)
		}
	}
}

// queued records an image of pa/app whose last tag was deleted.
func (s *siteRegistry) queued(digests ...string) {
	s.t.Helper()
	mustInsert(s.t, s.db, "registry_cleanups", pgdoc.M{"_id": "reg/pa/app@" + digests[0], "projectId": "pa", "serviceId": "reg", "repository": "pa/app", "digests": digests})
}

// Zot goes on listing a repository that holds no tag any more. The sweeps of a deletion that are cut early go on behind the
// repositories that are done, and do that only once no push from before can come any more.
func TestTeardownGoesOnBehindFinishedRepositories(t *testing.T) {
	const n, lists = 12, 5
	s := newSiteRegistry(t)
	repo := func(i int) string { return fmt.Sprintf("pa/r%02d", i) }
	var signatures []string
	for i := range n {
		image, _, _ := s.image(repo(i), "v1", repo(i))
		signatures = append(signatures, s.attach(repo(i), "", image, "signature"))
	}
	sweep := func() (asked []string, err error) {
		t.Helper()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		s.set(func() {
			s.before = func(_, path string) {
				if name, ok := strings.CutSuffix(path, "/tags/list"); ok {
					if asked = append(asked, strings.TrimPrefix(name, "/v2/")); len(asked) > lists {
						cancel()
					}
				}
			}
		})
		defer s.set(func() { s.before = nil })
		return asked, s.h.TeardownProject(ctx, "pa")
	}
	// The last pass is over, and the front may still hand on a manifest that came with it.
	s.deleting(registry.PassLifetime + 2*registry.WritePhaseTimeout)
	if _, err := sweep(); err == nil {
		t.Fatal("a sweep that was cut ended")
	}
	late, _, _ := s.image(repo(0), "late", "late")
	lateSignature := s.attach(repo(0), "", late, "signature")
	s.deleting(time.Hour)
	for i := range 3 {
		_, err := sweep()
		if want := i == 2; (err == nil) != want {
			t.Fatalf("sweep %d: %v", i, err)
		}
	}
	for i := range n {
		s.deleted(repo(i), signatures[i])
	}
	s.deleted(repo(0), late, lateSignature)
}

// The usage job works on the rows of a project whose deletion begins. What it holds ends before the deletion goes on, and
// it takes no other: it would forget the row that the deletion needs for the signature.
func TestTeardownTakesTheQueueFromTheUsageJob(t *testing.T) {
	s := newSiteRegistry(t)
	const repo = "pa/app"
	one, _, _ := s.image(repo, "one", "1")
	two, _, _ := s.image(repo, "two", "2")
	all := []string{one, two, s.attach(repo, "", one, "signature"), s.attach(repo, "", two, "signature")}
	s.queued(one)
	s.queued(two)
	var begun, removed atomic.Bool
	removing, usageDone, torn := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	s.set(func() {
		s.usage = `{"measuredAt":"2026-12-24T10:00:00Z","projects":{}}`
		s.before = func(method, path string) {
			switch {
			case method == http.MethodHead && strings.Contains(path, "/manifests/") && begun.CompareAndSwap(false, true):
				// The job has found the tag of the first row, and the deletion begins.
				s.deleting(time.Hour)
				go func() { torn <- s.h.TeardownProject(t.Context(), "pa") }()
				select {
				case <-removing:
					t.Error("the deletion did not wait for the usage job")
				case <-time.After(time.Second):
				}
			case method == http.MethodDelete && removed.CompareAndSwap(false, true):
				close(removing)
				select {
				case <-usageDone:
				case <-time.After(10 * time.Second):
				}
			}
		}
	})
	s.h.SyncRegistryUsage(t.Context())
	close(usageDone)
	if err := <-torn; err != nil {
		t.Fatal(err)
	}
	s.deleted(repo, all...)
}

// Whoever waited for the registry lock while the deletion began changes nothing: the usage job with a list from before, and
// a member's delete of a tag.
func TestRegistryDeletesStopAtADeletion(t *testing.T) {
	s := newSiteRegistry(t)
	const repo = "pa/app"
	one, _, _ := s.image(repo, "one", "1")
	two, _, _ := s.image(repo, "two", "2")
	s.queued(one)
	s.queued(two)
	var first sync.Once
	s.set(func() {
		s.usage = `{"measuredAt":"2026-12-24T10:00:00Z","projects":{}}`
		s.before = func(method, path string) {
			if strings.HasSuffix(path, "/tags/list") {
				first.Do(func() { s.deleting(time.Hour) })
			}
		}
	})
	s.h.SyncRegistryUsage(t.Context())
	if left, err := s.db.C("registry_cleanups").Count(t.Context(), pgdoc.M{"projectId": "pa"}); err != nil || left != 1 {
		t.Errorf("%d rows are left (%v), want the one that the job had not begun", left, err)
	}
	if _, err := s.db.C("project").SetByID(t.Context(), "pa", pgdoc.M{"status": project.StatusEnabled}, nil); err != nil {
		t.Fatal(err)
	}
	code := make(chan int, 1)
	if _, err := s.db.WithAdvisoryLock(t.Context(), "registry:pa", false, func() error {
		go func() {
			c, _ := s.do(sbxA, http.MethodDelete, "/project/pa/registry/tags?repository=app&tag=one", "")
			code <- c
		}()
		time.Sleep(time.Second) // it waits for the lock
		s.deleting(time.Hour)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if c := <-code; c != http.StatusConflict || !s.there(repo, "one") {
		t.Errorf("a delete that waited: %d, its tag is there: %v", c, s.there(repo, "one"))
	}
}

// Two tags name one index. The second worker reads it when the first has deleted it already, and must not forget its parts.
// A registry that fails on the read keeps the tags for the next sweep.
func TestTeardownKeepsThePartsOfAnIndex(t *testing.T) {
	s := newSiteRegistry(t)
	const repo = "pa/app"
	part, size, _ := s.image(repo, "", "part")
	signature := s.attach(repo, "", part, "signature of the part")
	index := s.index(repo, "one", map[string]int{part: size})
	s.retag(repo, index, "two")
	s.deleting(time.Hour)
	read := func(method, path string) bool {
		return method == http.MethodGet && strings.HasSuffix(path, "/manifests/"+index)
	}
	s.set(func() { s.refuse = read })
	if err := s.h.TeardownProject(t.Context(), "pa"); err == nil || !s.there(repo, "one") || !s.there(repo, "two") {
		t.Fatalf("an index that could not be read: %v, its tags are there: %v, %v", err, s.there(repo, "one"), s.there(repo, "two"))
	}
	var reads atomic.Int32
	both := make(chan struct{})
	s.set(func() {
		s.refuse = nil
		s.before = func(method, path string) {
			if !read(method, path) {
				return
			}
			switch reads.Add(1) {
			case 1:
				select {
				case <-both:
				case <-time.After(10 * time.Second):
					t.Error("the index was read once: this test shows nothing")
				}
			case 2:
				close(both)
				for end := time.Now().Add(10 * time.Second); s.there(repo, index) && time.Now().Before(end); {
					time.Sleep(20 * time.Millisecond)
				}
			}
		}
	})
	if err := s.h.TeardownProject(t.Context(), "pa"); err != nil {
		t.Fatal(err)
	}
	s.deleted(repo, index, part, signature)
}

// Zot keeps an artifact that names a subject for ever, so a failed delete of one is tried again. An image without a subject
// does not hold up the deletion: the registry's clean-up takes it.
func TestTeardownTriesAnArtifactAgain(t *testing.T) {
	s := newSiteRegistry(t)
	const repo = "pa/app"
	image, _, _ := s.image(repo, "v1", "1")
	artifact := s.attach(repo, "", "sha256:"+strings.Repeat("a", 64), "its subject is not there")
	s.queued(artifact)
	s.deleting(time.Hour)
	refuse := func(digests ...string) {
		s.set(func() {
			s.refuse = func(method, path string) bool {
				return method == http.MethodDelete && slices.ContainsFunc(digests, func(d string) bool { return strings.HasSuffix(path, d) })
			}
		})
	}
	refuse(image, artifact)
	if err := s.h.TeardownProject(t.Context(), "pa"); err == nil || !strings.Contains(err.Error(), artifact) {
		t.Fatalf("an artifact that could not be deleted: %v", err)
	}
	if kept, err := s.db.C(registry.TeardownCleanups).Exists(t.Context(), pgdoc.M{"_id": "reg/" + repo + "@" + artifact}); err != nil || !kept {
		t.Errorf("the row of the artifact is there: %v (%v)", kept, err)
	}
	refuse(image)
	if err := s.h.TeardownProject(t.Context(), "pa"); err != nil {
		t.Fatal(err)
	}
	s.deleted(repo, artifact, "v1")
}

// The usage job of a replica from before this table runs between the row of an image and the delete of its manifest. It
// sees the tag and forgets every row that it finds for the image.
func TestTeardownKeepsItsRowsFromAnOlderReplica(t *testing.T) {
	s := newSiteRegistry(t)
	const repo = "pa/app"
	tagged, _, _ := s.image(repo, "v1", "1")
	pulled, _, _ := s.image(repo, "", "2")
	waiting, _, _ := s.image(repo, "", "3")
	all := []string{tagged, pulled, waiting}
	for _, digest := range all {
		all = append(all, s.attach(repo, "", digest, "signature of "+digest))
	}
	mustInsert(t, s.db, "registry_pulls", pgdoc.M{"_id": "reg/" + repo + "@" + pulled, "serviceId": "reg", "projectId": "pa", "repository": repo, "digest": pulled, "lastPulledAt": time.Now()})
	s.queued(waiting)
	s.deleting(time.Hour)
	s.set(func() {
		s.before = func(method, _ string) {
			if method == http.MethodDelete {
				if _, err := s.db.C("registry_cleanups").DeleteMany(t.Context(), pgdoc.M{"serviceId": "reg"}); err != nil {
					t.Error(err)
				}
			}
		}
	})
	if err := s.h.TeardownProject(t.Context(), "pa"); err != nil {
		t.Fatal(err)
	}
	s.deleted(repo, all...)
}

// An older replica can also end a deletion that a newer one began. The usage job goes on with the rows that it left.
func TestUsageJobEndsWhatAnOlderReplicaLeft(t *testing.T) {
	s := newSiteRegistry(t)
	const repo = "pa/app"
	image, _, _ := s.image(repo, "", "1")
	signature := s.attach(repo, "", image, "signature")
	mustInsert(t, s.db, registry.TeardownCleanups, pgdoc.M{"_id": "reg/" + repo + "@" + image, "projectId": "pa", "serviceId": "reg", "repository": repo, "digests": []string{image}})
	s.deleting(0)
	s.h.SyncRegistryUsage(t.Context())
	if !s.there(repo, signature) {
		t.Error("the usage job took a row from a deletion that runs")
	}
	if _, err := s.db.C("project").SetByID(t.Context(), "pa", pgdoc.M{"status": project.StatusDeleted}, nil); err != nil {
		t.Fatal(err)
	}
	s.h.SyncRegistryUsage(t.Context())
	s.deleted(repo, image, signature)
	if left, err := s.db.C(registry.TeardownCleanups).Count(t.Context(), pgdoc.M{}); err != nil || left != 0 {
		t.Errorf("%d rows left: %v", left, err)
	}
}

// indexed pushes an index without a tag that holds these manifests.
func (s *siteRegistry) indexed(repo string, digests ...string) string {
	s.t.Helper()
	parts := map[string]int{}
	for _, digest := range digests {
		_, _, body := s.raw(http.MethodGet, repo, "/v2/"+repo+"/manifests/"+digest, "", nil)
		parts[digest] = len(body)
	}
	return s.index(repo, "", parts)
}

// Zot refuses to delete what is inside an index. Here the index goes after the first try at each of its parts: a signature,
// what is attached to that one, and an artifact that has a row of its own.
func TestTeardownDeletesAnAttachmentInsideAnIndex(t *testing.T) {
	s := newSiteRegistry(t)
	const repo = "pa/app"
	image, _, _ := s.image(repo, "v1", "1")
	signature := s.attach(repo, "", image, "signature")
	second := s.attach(repo, "", signature, "signature of the signature")
	artifact := s.attach(repo, "", "sha256:"+strings.Repeat("a", 64), "its subject is not there")
	index := s.indexed(repo, signature, second, artifact)
	outer := s.indexed(repo, index)
	for _, digest := range []string{index, outer, artifact} {
		s.queued(digest)
	}
	s.deleting(time.Hour)
	var mu sync.Mutex
	tried := map[string]bool{}
	s.set(func() {
		s.before = func(method, path string) {
			if method != http.MethodDelete {
				return
			}
			_, digest, _ := strings.Cut(path, "/manifests/")
			mu.Lock()
			tried[digest] = true
			mu.Unlock()
			for end := time.Now().Add(10 * time.Second); digest == outer; time.Sleep(20 * time.Millisecond) {
				mu.Lock()
				ready := tried[second] && tried[artifact] && tried[index]
				mu.Unlock()
				if ready {
					time.Sleep(300 * time.Millisecond) // their answers
					return
				}
				if time.Now().After(end) {
					t.Error("the parts were not tried first: this test shows nothing")
					return
				}
			}
		}
	})
	if err := s.h.TeardownProject(t.Context(), "pa"); err != nil {
		t.Fatal(err)
	}
	s.deleted(repo, image, signature, second, artifact, index, outer)
}

// Nothing names the index that holds the signature. The deletion waits until the registry's clean-up has taken it, goes on
// with the other repositories, and does not wait for ever: an index that names a subject itself is never taken.
func TestTeardownWaitsForAnIndexThatNothingNames(t *testing.T) {
	for _, taken := range []bool{true, false} {
		t.Run(fmt.Sprintf("taken=%v", taken), func(t *testing.T) {
			s := newSiteRegistry(t)
			const repo = "pa/app"
			image, _, _ := s.image(repo, "v1", "1")
			signature := s.attach(repo, "", image, "signature")
			index := s.indexed(repo, signature)
			other, _, _ := s.image("pa/other", "v1", "2")
			s.deleting(time.Hour)
			for range 2 {
				if err := s.h.TeardownProject(t.Context(), "pa"); err == nil || !strings.Contains(err.Error(), "inside an index") {
					t.Fatalf("a signature that cannot go: %v", err)
				}
			}
			var p pgdoc.M
			if _, err := s.db.C("project").Get(t.Context(), "pa", &p); err != nil || p["status"] != project.StatusDeleteInProgress || !strings.Contains(fmt.Sprint(p["provisionFailures"]), "inside an index") {
				t.Errorf("the project shows %v (%v)", p, err)
			}
			if s.there(repo, image) || s.there("pa/other", other) {
				t.Error("an image waits for the signature")
			}
			if taken {
				if code, _, body := s.raw(http.MethodDelete, repo, "/v2/"+repo+"/manifests/"+index, "", nil); code != http.StatusAccepted {
					t.Fatalf("delete the index: %d %s", code, body)
				}
			} else if n, err := s.db.C(registry.TeardownCleanups).SetFields(t.Context(), pgdoc.M{"projectId": "pa"}, pgdoc.M{"createdAt": time.Now().Add(-9 * 24 * time.Hour)}, nil); err != nil || n != 1 {
				t.Fatalf("%d rows wait (%v), want the one of the image", n, err)
			}
			if err := s.h.TeardownProject(t.Context(), "pa"); err != nil {
				t.Fatal(err)
			}
			s.deleted("pa/other", other)
			if s.there(repo, signature) == taken {
				t.Errorf("the signature is there: %v", !taken)
			}
		})
	}
}

// Zot takes an index that it cannot read, and answers 500 for it from then on. One inside an image, or one with a tag, keeps
// nothing else, and the deletion gives it up after a while.
func TestTeardownPassesOverWhatTheRegistryCannotRead(t *testing.T) {
	s := newSiteRegistry(t)
	const repo = "pa/app"
	unread := func(tag, what string) string {
		digest, _ := s.manifest(repo, tag, ociIndexType, []byte(fmt.Sprintf(`{"schemaVersion":2,"mediaType":%q,"manifests":[],"layers":%q}`, ociIndexType, what)))
		if code, _, _ := s.raw(http.MethodGet, repo, "/v2/"+repo+"/manifests/"+digest, "", nil); code != http.StatusInternalServerError {
			t.Fatalf("the registry answers %d for the manifest: this test shows nothing", code)
		}
		return digest
	}
	inside := unread("", "inside an image")
	unread("bad", "with a tag")
	part, size, _ := s.image(repo, "", "part")
	index := s.index(repo, "v1", map[string]int{part: size, inside: 100})
	image, _, _ := s.image(repo, "v2", "2")
	good := []string{index, part, image, s.attach(repo, "", part, "signature of the part"), s.attach(repo, "", image, "signature")}
	other, _, _ := s.image("pa/other", "v1", "3")
	s.deleting(time.Hour)
	if err := s.h.TeardownProject(t.Context(), "pa"); err == nil || !strings.Contains(err.Error(), "fails on a manifest") {
		t.Fatalf("a manifest that the registry cannot read: %v", err)
	}
	for i, digest := range good {
		if s.there(repo, digest) {
			t.Errorf("number %d waits for a manifest that the registry cannot read", i)
		}
	}
	if s.there("pa/other", other) {
		t.Error("another repository waits for it")
	}
	var p pgdoc.M
	if _, err := s.db.C("project").Get(t.Context(), "pa", &p); err != nil || p["status"] != project.StatusDeleteInProgress || !strings.Contains(fmt.Sprint(p["provisionFailures"]), "fails on a manifest") {
		t.Errorf("the project shows %v (%v)", p, err)
	}
	if n, err := s.db.C(registry.TeardownCleanups).SetFields(t.Context(), pgdoc.M{"projectId": "pa"}, pgdoc.M{"createdAt": time.Now().Add(-9 * 24 * time.Hour)}, nil); err != nil || n != 2 {
		t.Fatalf("%d rows wait (%v), want that of the image and that of the tag", n, err)
	}
	if err := s.h.TeardownProject(t.Context(), "pa"); err != nil {
		t.Fatal(err)
	}
	s.deleted("pa/other", other)
}

// The registry fails on a tag for some time only: the deletion comes back for it, its part and its signature, although the
// repository was done.
func TestTeardownComesBackForATagThatFailed(t *testing.T) {
	f, b, read := bigTeardown(t, 3)
	b.fails = "v0"
	for range 2 {
		if err := f.h.TeardownProject(t.Context(), "pa"); err == nil || !strings.Contains(err.Error(), "pa/app:v0") {
			t.Fatalf("a tag that the registry fails on: %v", err)
		}
	}
	if len(b.tags) != 1 || len(b.manifests) != 3 {
		t.Errorf("%d tags and %d manifests are left, want the tag with its part and its signature", len(b.tags), len(b.manifests))
	}
	b.fails = ""
	if err := f.h.TeardownProject(t.Context(), "pa"); err != nil {
		t.Fatal(err)
	}
	if len(b.manifests) != 0 || read()["status"] != project.StatusDeleted {
		t.Errorf("%d manifests are left, the project is %v", len(b.manifests), read()["status"])
	}
}

// A tag and a row that fail for another reason keep no other tag, row or repository, and the next sweep has them again.
func TestTeardownGoesOnPastFailures(t *testing.T) {
	s := newSiteRegistry(t)
	bad, _, _ := s.image("pa/a", "bad", "1")
	good, _, _ := s.image("pa/a", "good", "2")
	goodSignature := s.attach("pa/a", "", good, "signature")
	stuck := s.attach("pa/app", "", "sha256:"+strings.Repeat("a", 64), "its subject is not there")
	loose := s.attach("pa/app", "", "sha256:"+strings.Repeat("b", 64), "its subject is not there either")
	s.queued(stuck)
	s.queued(loose)
	s.deleting(time.Hour)
	s.set(func() {
		s.refuse = func(_, path string) bool {
			return strings.HasSuffix(path, "/manifests/bad") || strings.HasSuffix(path, "/manifests/"+stuck)
		}
	})
	if err := s.h.TeardownProject(t.Context(), "pa"); err == nil || !strings.Contains(err.Error(), "/manifests/bad") || !strings.Contains(err.Error(), stuck) {
		t.Fatalf("a tag and a row that fail: %v", err)
	}
	if s.there("pa/a", good) || s.there("pa/a", goodSignature) || s.there("pa/app", loose) || !s.there("pa/a", bad) || !s.there("pa/app", stuck) {
		t.Error("want the tag and the row that fail to be left, and nothing else")
	}
	s.set(func() { s.refuse = nil })
	if err := s.h.TeardownProject(t.Context(), "pa"); err != nil {
		t.Fatal(err)
	}
	s.deleted("pa/a", bad)
	s.deleted("pa/app", stuck)
}

// Zot passes over a field that an image does not have, here one that would be the parts of an index. The platform reads it as
// far as it can: such a part keeps neither the index nor the good parts.
func TestTeardownTakesAPartWithAStrangeField(t *testing.T) {
	s := newSiteRegistry(t)
	const repo = "pa/app"
	strange := func(tag, what string) (string, int) {
		config := []byte(fmt.Sprintf(`{"what":%q}`, what))
		digest, length := s.manifest(repo, tag, ociImageType, []byte(fmt.Sprintf(`{"schemaVersion":2,"mediaType":%q,"config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":%q,"size":%d},`+
			`"layers":[{"mediaType":"application/vnd.oci.image.layer.v1.tar","digest":%q,"size":%d}],"manifests":{"a":1}}`, ociImageType, s.blob(repo, config), len(config), s.blob(repo, ociLayer), len(ociLayer))))
		if !s.there(repo, digest) {
			t.Fatal("the registry did not take the manifest: this test shows nothing")
		}
		return digest, length
	}
	inside, length := strange("", "inside an index")
	tagged, _ := strange("strange", "with a tag")
	part, size, _ := s.image(repo, "", "part")
	index := s.index(repo, "v1", map[string]int{inside: length, part: size})
	all := []string{index, inside, part, tagged, s.attach(repo, "", inside, "signature of the strange part"), s.attach(repo, "", part, "signature of the part")}
	s.deleting(time.Hour)
	if err := s.h.TeardownProject(t.Context(), "pa"); err != nil {
		t.Fatal(err)
	}
	s.deleted(repo, all...)
}

// A pull names an index alone. When its tag cannot be read, or the index itself, the deletion must not delete it by that
// digest before it knows the parts: nothing names their signatures then.
func TestTeardownReadsAnIndexThatAPullNames(t *testing.T) {
	for _, fails := range []string{"tag", "tag and index", "nothing"} {
		t.Run(fails, func(t *testing.T) {
			s := newSiteRegistry(t)
			const repo = "pa/app"
			part, size, _ := s.image(repo, "", "part")
			signature := s.attach(repo, "", part, "signature of the part")
			tag := "v1"
			if fails == "nothing" {
				tag = "" // its tag went to a later push
			}
			index := s.index(repo, tag, map[string]int{part: size})
			mustInsert(t, s.db, "registry_pulls", pgdoc.M{"_id": "reg/" + repo + "@" + index, "serviceId": "reg", "projectId": "pa", "repository": repo, "digest": index, "lastPulledAt": time.Now()})
			s.deleting(time.Hour)
			if fails != "nothing" {
				var tagReads atomic.Int32
				s.set(func() {
					s.refuse = func(method, path string) bool {
						return method == http.MethodHead && strings.HasSuffix(path, "/manifests/v1") && tagReads.Add(1) == 1 ||
							fails == "tag and index" && method == http.MethodGet && strings.HasSuffix(path, "/manifests/"+index)
					}
				})
				if err := s.h.TeardownProject(t.Context(), "pa"); err == nil {
					t.Fatal("a sweep that could not read a tag ended")
				}
				if fails == "tag and index" && !s.there(repo, index) {
					t.Error("the index went before its parts were known")
				}
				s.set(func() { s.refuse = nil })
			}
			if err := s.h.TeardownProject(t.Context(), "pa"); err != nil {
				t.Fatal(err)
			}
			s.deleted(repo, index, part, signature)
		})
	}
}

// The registry fails for some time on an index inside an image. It waits until its own parts are known.
func TestTeardownReadsAnInnerIndexAgain(t *testing.T) {
	f, b, read := bigTeardown(t, 1)
	inner, part := bigDigest(2, 0), bigDigest(5, 0)
	b.manifests[inner] = bigManifest{parts: []string{part}}
	b.manifests[part] = bigManifest{}
	b.manifests[bigDigest(3, 1)] = bigManifest{subject: part}
	reads := 0
	b.onRead = func(digest string) int {
		if digest == inner {
			if reads++; reads <= 2 {
				return http.StatusInternalServerError
			}
		}
		return 0
	}
	for i := 0; i < 3 && read()["status"] != project.StatusDeleted; i++ {
		if err := f.h.TeardownProject(t.Context(), "pa"); err != nil {
			t.Logf("sweep %d: %v", i, err)
		}
	}
	if reads < 3 || len(b.manifests) != 0 || read()["status"] != project.StatusDeleted {
		t.Errorf("%d reads, %d manifests are left, the project is %v", reads, len(b.manifests), read()["status"])
	}
}

// More signatures wait inside an index that nothing names than one sweep gets through. Those that waited too long are given
// up one by one, so sweeps that are cut get to the end. A registry that is away ends no wait.
func TestTeardownGivesUpRowsInSweepsThatAreCut(t *testing.T) {
	const n, lookups = 40, 24
	f, b, read := bigTeardown(t, 0)
	holder := bigManifest{}
	for i := range n {
		signature := bigDigest(3, i)
		b.manifests[signature] = bigManifest{subject: bigDigest(1, i)}
		holder.parts = append(holder.parts, signature)
		mustInsert(t, f.db, registry.TeardownCleanups, pgdoc.M{"_id": "reg/pa/app@" + bigDigest(1, i), "projectId": "pa", "serviceId": "reg", "repository": "pa/app",
			"digests": []string{bigDigest(1, i)}, "createdAt": time.Now().Add(-9 * 24 * time.Hour)})
	}
	b.manifests[bigDigest(6, 0)] = holder
	rows := func() int64 {
		t.Helper()
		left, err := f.db.C(registry.TeardownCleanups).Count(t.Context(), pgdoc.M{"projectId": "pa"})
		if err != nil {
			t.Fatal(err)
		}
		return left
	}
	b.refuse = true
	if err := f.h.TeardownProject(t.Context(), "pa"); err == nil || rows() != n {
		t.Fatalf("a registry that refuses the platform: %v, %d rows are left of %d", err, rows(), n)
	}
	b.refuse = false
	for sweep := 1; read()["status"] != project.StatusDeleted; sweep++ {
		before := rows()
		ctx, cancel := context.WithCancel(t.Context())
		asked := 0
		b.onReferrers = func() {
			if asked++; asked == lookups {
				cancel()
			}
		}
		err := f.h.TeardownProject(ctx, "pa")
		cancel()
		t.Logf("sweep %d: %d of %d rows are left, %v", sweep, rows(), before, err)
		if err != nil && rows() >= before {
			t.Fatalf("sweep %d got nowhere: %v", sweep, err)
		}
	}
}
