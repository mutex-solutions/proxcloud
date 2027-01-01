package project

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/registrypins"
)

const (
	tProj = "6a4d47094f34c7e7d800e7b0"
	tTpl  = "0123456789abcdef0123"
	tHost = "192.0.2.10"
)

var tDigest = "sha256:" + strings.Repeat("ab", 32)

func TestRegistryKeys(t *testing.T) {
	repo := "t/" + tProj + "/" + tTpl
	full := tHost + "/" + repo
	cases := map[string][]string{
		full + "@" + tDigest:                          {repo + "@" + tDigest},
		full + ":build-1":                             {repo + ":build-1"},
		full + ":build-1@" + tDigest:                  {repo + ":build-1", repo + "@" + tDigest},
		"python:3.12-slim":                            nil,
		tHost + "/library/sandbox-base@" + tDigest:    nil, // the built-ins are never pruned
		"198.51.100.1/t/" + tProj + "/" + tTpl + ":x": nil, // another registry
		full + "@sha256:short":                        nil,
	}
	for ref, want := range cases {
		got := registryKeys(tHost, ref)
		sort.Strings(got)
		sort.Strings(want)
		if !reflect.DeepEqual(got, want) && !(len(got) == 0 && len(want) == 0) {
			t.Errorf("registryKeys(%q) = %v, want %v", ref, got, want)
		}
	}
}

func TestPruneCandidates(t *testing.T) {
	now := time.Date(2026, 11, 6, 12, 0, 0, 0, time.UTC)
	repo := "t/" + tProj + "/" + tTpl
	old := now.Add(-48 * time.Hour)
	d2 := "sha256:" + strings.Repeat("cd", 32)
	d3 := "sha256:" + strings.Repeat("ef", 32)
	arts := []registryArtifact{
		{Repo: repo, Digest: tDigest, Created: old, Tags: []string{"b1"}},                        // live by digest
		{Repo: repo, Digest: d2, Created: old, Tags: []string{"b2"}},                             // live by tag (build in progress)
		{Repo: repo, Digest: d3, Created: old, Tags: []string{"b3"}},                             // unreferenced: delete
		{Repo: repo, Digest: "sha256:" + strings.Repeat("11", 32), Created: now.Add(-time.Hour)}, // too new
		{Repo: repo, Digest: "sha256:" + strings.Repeat("22", 32)},                               // age unknown
		{Repo: "t/other/repo", Digest: d3, Created: old},                                         // not a template repo
		{Repo: "library/sandbox-base", Digest: d3, Created: old},                                 // a built-in
		{Repo: repo, Digest: "sha256:bad", Created: old},                                         // bad digest
	}
	live := map[string]bool{repo + "@" + tDigest: true, repo + ":b2": true}
	got := pruneCandidates(arts, live, now, RegistryPruneGrace)
	if len(got) != 1 || got[0].Digest != d3 {
		t.Fatalf("candidates = %+v", got)
	}
}

// fakeOCI is a registry speaking the OCI distribution API the way Zot does for the gc account.
func fakeOCI(t *testing.T, deleted *[]string) *httptest.Server {
	repo := "t/" + tProj + "/" + tTpl
	cfgDigest := "sha256:" + strings.Repeat("99", 32)
	return httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, p, ok := r.BasicAuth(); !ok || u != "gc" || p != "pw" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch p := r.URL.Path; {
		case r.Method == http.MethodGet && p == "/v2/_catalog":
			_ = json.NewEncoder(w).Encode(map[string]any{"repositories": []string{"library/sandbox-base", repo}})
		case r.Method == http.MethodGet && p == "/v2/"+repo+"/tags/list":
			_ = json.NewEncoder(w).Encode(map[string]any{"name": repo, "tags": []string{"b1", "b1-again"}})
		case r.Method == http.MethodGet && strings.HasPrefix(p, "/v2/"+repo+"/manifests/"):
			if !strings.Contains(r.Header.Get("Accept"), "application/vnd.oci.image.manifest.v1+json") {
				t.Errorf("manifest GET without the OCI accept header: %q", r.Header.Get("Accept"))
			}
			w.Header().Set("Docker-Content-Digest", tDigest)
			_ = json.NewEncoder(w).Encode(map[string]any{"mediaType": "application/vnd.oci.image.manifest.v1+json", "config": map[string]any{"digest": cfgDigest}})
		case r.Method == http.MethodGet && p == "/v2/"+repo+"/blobs/"+cfgDigest:
			_, _ = w.Write([]byte(`{"created":"2026-11-01T00:00:00Z","architecture":"amd64"}`))
		case r.Method == http.MethodDelete && strings.HasPrefix(p, "/v2/"+repo+"/manifests/"):
			*deleted = append(*deleted, p[strings.LastIndex(p, "/")+1:])
			w.WriteHeader(http.StatusAccepted)
		default:
			t.Errorf("unexpected %s %s", r.Method, p)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
}

func TestOCIRegistryClient(t *testing.T) {
	var deleted []string
	srv := fakeOCI(t, &deleted)
	defer srv.Close()
	reg := &ociRegistry{base: srv.URL, cred: sandbox.RegistryCredential{User: "gc", Password: "pw"}, http: srv.Client()}
	arts, err := reg.artifacts(context.Background(), "t/")
	if err != nil {
		t.Fatal(err)
	}
	// library/ is skipped; both tags on one digest are one image; created comes from the image config.
	if len(arts) != 1 || arts[0].Repo != "t/"+tProj+"/"+tTpl || arts[0].Digest != tDigest || len(arts[0].Tags) != 2 ||
		!arts[0].Created.Equal(time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("artifacts = %+v", arts)
	}
	if err := reg.delete(context.Background(), arts[0]); err != nil || len(deleted) != 1 || deleted[0] != tDigest {
		t.Fatalf("delete: %v %v", deleted, err)
	}
	bad := &ociRegistry{base: srv.URL, cred: sandbox.RegistryCredential{User: "gc", Password: "wrong"}, http: srv.Client()}
	if _, err := bad.artifacts(context.Background(), "t/"); err == nil {
		t.Fatal("a refused listing must be an error (nothing may be deleted on a partial view)")
	}
}

func TestDeleteProjectImages(t *testing.T) {
	var deleted []string
	srv := fakeOCI(t, &deleted)
	defer srv.Close()
	reg := &ociRegistry{base: srv.URL, cred: sandbox.RegistryCredential{User: "gc", Password: "pw"}, http: srv.Client()}
	if err := deleteRepoImages(context.Background(), reg, "6a4d47094f34c7e7d800e7b1", false); !errors.Is(err, registrypins.ErrOperatorHold) || len(deleted) != 0 {
		t.Fatalf("another project's images: %v %v", deleted, err)
	}
	if err := deleteRepoImages(context.Background(), reg, tProj, true); err != nil || len(deleted) != 0 {
		t.Fatalf("dry run deleted: %v %v", deleted, err)
	}
	if err := deleteRepoImages(context.Background(), reg, tProj, false); !errors.Is(err, registrypins.ErrOperatorHold) || len(deleted) != 0 {
		t.Fatalf("real teardown must hold without DELETE: %v %v", deleted, err)
	}
}

func TestRealRegistryPruneEntryPointsHoldWithoutHTTP(t *testing.T) {
	var requests, deletes int
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.Method == http.MethodDelete {
			deletes++
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()
	reg := &ociRegistry{base: srv.URL, http: srv.Client()}
	var h Handler // no DB/cluster is needed: HOLD must precede all I/O
	if n, err := h.pruneRegistry(context.Background(), tHost, nil, reg, false, 0, func(time.Duration) { t.Fatal("real prune waited") }); n != 0 || !errors.Is(err, registrypins.ErrOperatorHold) {
		t.Fatalf("real scheduled prune=%d %v", n, err)
	}
	if err := deleteRepoImages(context.Background(), reg, tProj, false); !errors.Is(err, registrypins.ErrOperatorHold) {
		t.Fatal(err)
	}
	cfg := sandbox.Config{TemplateRegistry: strings.TrimPrefix(srv.URL, "https://") + "/t", RegistryPrune: "on", RegistryGC: sandbox.RegistryCredential{User: "gc", Password: "not-sent"}}
	// The hold keeps the images, never the deletion of the project.
	if err := deleteProjectImages(context.Background(), cfg, tProj); err != nil {
		t.Fatal(err)
	}
	for _, incomplete := range []sandbox.Config{{RegistryPrune: "on"}, {RegistryPrune: "on", TemplateRegistry: tHost + "/t"}, {RegistryPrune: "on", RegistryGC: cfg.RegistryGC}} {
		if err := deleteProjectImages(context.Background(), incomplete, tProj); err != nil {
			t.Fatalf("incomplete ON config blocks the project: %v", err)
		}
	}
	cfg.RegistryPrune = ""
	if err := deleteProjectImages(context.Background(), cfg, tProj); err != nil {
		t.Fatal(err)
	}
	if requests != 0 || deletes != 0 {
		t.Fatalf("held/off operations made requests=%d DELETE=%d", requests, deletes)
	}
}

func TestPruneTarget(t *testing.T) {
	gc := sandbox.RegistryCredential{User: "gc", Password: "pw"}
	host, _, mode, cred, err := pruneTarget([]sandbox.Config{
		{TemplateRegistry: tHost + "/t", RegistryPrune: "on", RegistryGC: gc},
		{TemplateRegistry: tHost + "/t/", RegistryPrune: "dry-run"},
		{}, // no registry: not a user of it
	})
	if err != nil || host != tHost || mode != "dry-run" || cred != gc {
		t.Fatalf("target %q %q %v %v", host, mode, cred, err)
	}
	if _, _, _, _, err := pruneTarget([]sandbox.Config{{TemplateRegistry: tHost + "/t"}, {TemplateRegistry: "198.51.100.1/t"}}); err == nil {
		t.Fatal("two registries: each would see the other's images as unreferenced")
	}
}

// fakeS3 records what the context store sends: the payload hash header of every request, and the operations.
type fakeS3 struct {
	mu      sync.Mutex
	ops     []string
	hashes  []string
	objects map[string][]byte
	parts   map[string][]byte
}

func (f *fakeS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	body, _ := io.ReadAll(r.Body)
	q := r.URL.Query()
	f.hashes = append(f.hashes, r.Header.Get("X-Amz-Content-Sha256"))
	switch {
	case r.Method == http.MethodPost && q.Has("uploads"):
		f.ops = append(f.ops, "create")
		_, _ = w.Write([]byte(`<InitiateMultipartUploadResult><Bucket>b</Bucket><Key>k</Key><UploadId>u1</UploadId></InitiateMultipartUploadResult>`))
	case r.Method == http.MethodPut && q.Has("partNumber"):
		f.ops = append(f.ops, "part")
		f.parts[q.Get("partNumber")] = body
		w.Header().Set("ETag", `"e`+q.Get("partNumber")+`"`)
	case r.Method == http.MethodPost && q.Has("uploadId"):
		f.ops = append(f.ops, "complete")
		var all []byte
		for i := 1; i <= len(f.parts); i++ {
			all = append(all, f.parts[string(rune('0'+i))]...)
		}
		f.objects[r.URL.Path] = all
		_, _ = w.Write([]byte(`<CompleteMultipartUploadResult><ETag>"x-2"</ETag></CompleteMultipartUploadResult>`))
	case r.Method == http.MethodPut:
		f.ops = append(f.ops, "put")
		f.objects[r.URL.Path] = body
	default:
		w.WriteHeader(http.StatusBadRequest)
	}
}

func TestBuildStorePutSingleAndMultipart(t *testing.T) {
	f := &fakeS3{objects: map[string][]byte{}, parts: map[string][]byte{}}
	srv := httptest.NewServer(f)
	defer srv.Close()
	bs, err := buildStorage(sandbox.Config{BuildStorage: sandbox.BuildStorage{Endpoint: srv.URL, Bucket: "b", AccessKey: "a", SecretKey: "s"}})
	if err != nil {
		t.Fatal(err)
	}
	small := []byte("a small context")
	if err := bs.put(context.Background(), "p/t/h1.tar", bytes.NewReader(small)); err != nil {
		t.Fatal(err)
	}
	big := make([]byte, contextPartSize+1234)
	_, _ = rand.Read(big)
	// A stream that is not seekable, as an HTTP request body is.
	if err := bs.put(context.Background(), "p/t/h2.tar", io.MultiReader(bytes.NewReader(big))); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(f.ops, ","); got != "put,create,part,part,complete" {
		t.Fatalf("operations %s", got)
	}
	if !bytes.Equal(f.objects["/b/p/t/h1.tar"], small) || !bytes.Equal(f.objects["/b/p/t/h2.tar"], big) {
		t.Fatal("the stored objects differ from what was uploaded")
	}
	for i, h := range f.hashes {
		if f.ops[i] != "create" && f.ops[i] != "complete" && h != "UNSIGNED-PAYLOAD" {
			t.Errorf("%s sent payload hash %q, want UNSIGNED-PAYLOAD", f.ops[i], h)
		}
	}
	// Presigned GETs name the endpoint the nodes reach.
	bs, _ = buildStorage(sandbox.Config{BuildStorage: sandbox.BuildStorage{Endpoint: srv.URL, PodEndpoint: "http://198.51.100.7:9000", Bucket: "b", AccessKey: "a", SecretKey: "s"}})
	u, err := bs.fetchURL(context.Background(), "p/t/h1.tar")
	if err != nil || !strings.HasPrefix(u, "http://198.51.100.7:9000/b/p/t/h1.tar?") || !strings.Contains(u, "X-Amz-Signature=") {
		t.Fatalf("presigned %s %v", u, err)
	}
}

// A project over its context cap loses its oldest contexts past contextEvictAge, and never a recent one.
func TestContextBudgetEvictsOldest(t *testing.T) {
	now := time.Now().UTC()
	type obj struct {
		key  string
		size int64
		age  time.Duration
	}
	objs := []obj{
		{"p/t/new.tar", 4 << 30, time.Minute},
		{"p/t/old2.tar", 3 << 30, 48 * time.Hour},
		{"p/t/old1.tar", 3 << 30, 72 * time.Hour},
	}
	var mu sync.Mutex
	var deleted []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Query().Get("list-type") == "2":
			var b strings.Builder
			b.WriteString(`<ListBucketResult><Name>b</Name><IsTruncated>false</IsTruncated>`)
			for _, o := range objs {
				b.WriteString(`<Contents><Key>` + o.key + `</Key><Size>` + strconv.FormatInt(o.size, 10) + `</Size><LastModified>` +
					now.Add(-o.age).Format(time.RFC3339) + `</LastModified></Contents>`)
			}
			b.WriteString(`</ListBucketResult>`)
			_, _ = w.Write([]byte(b.String()))
		case r.Method == http.MethodDelete:
			deleted = append(deleted, strings.TrimPrefix(r.URL.Path, "/b/"))
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()
	bs, err := buildStorage(sandbox.Config{BuildStorage: sandbox.BuildStorage{Endpoint: srv.URL, Bucket: "b", AccessKey: "a", SecretKey: "s"}})
	if err != nil {
		t.Fatal(err)
	}
	// 10 GiB used of 10: a 2 GiB upload needs old1 (3 GiB) gone, not old2 nor new.
	n, err := bs.contextBudget(context.Background(), "p", 2<<30, 0)
	if err != nil || n != 2<<30 || len(deleted) != 1 || deleted[0] != "p/t/old1.tar" {
		t.Fatalf("budget %d %v deleted %v", n, err, deleted)
	}
	// An upload in progress counts too: with 2 GiB more in use old2 goes as well.
	deleted = nil
	if n, err := bs.contextBudget(context.Background(), "p", 2<<30, 2<<30); err != nil || n != 2<<30 || len(deleted) != 2 {
		t.Fatalf("budget %d %v deleted %v", n, err, deleted)
	}
	// Only recent contexts over the cap: nothing is evicted and nothing fits.
	deleted, objs = nil, []obj{{"p/t/a.tar", 6 << 30, time.Minute}, {"p/t/b.tar", 5 << 30, time.Minute}}
	if n, err := bs.contextBudget(context.Background(), "p", 0, 0); err != nil || n > 0 || len(deleted) != 0 {
		t.Fatalf("budget %d %v deleted %v", n, err, deleted)
	}
}

// pagedS3 is a bucket that stores keys only, lists one object per page and refuses a page or a delete by its key.
type pagedS3 struct {
	mu     sync.Mutex
	keys   []string
	refuse map[string]bool // "GET <key the page begins after>" or "DELETE <key>"
}

func (f *pagedS3) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key, after := strings.TrimPrefix(r.URL.Path, "/b/"), r.URL.Query().Get("continuation-token")
	if r.Method == http.MethodGet {
		key = after
	}
	if f.refuse[r.Method+" "+key] {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`<Error><Code>AccessDenied</Code></Error>`))
		return
	}
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if r.Method == http.MethodPut {
		f.keys = append(f.keys, key)
		slices.Sort(f.keys)
		return
	}
	if r.Method == http.MethodDelete {
		f.keys = slices.DeleteFunc(f.keys, func(k string) bool { return k == key })
		w.WriteHeader(http.StatusNoContent)
		return
	}
	var left []string
	for _, k := range f.keys {
		if k > after && strings.HasPrefix(k, r.URL.Query().Get("prefix")) {
			left = append(left, k)
		}
	}
	page := `<IsTruncated>false</IsTruncated>`
	if len(left) > 1 {
		page = `<IsTruncated>true</IsTruncated><NextContinuationToken>` + left[0] + `</NextContinuationToken>`
	}
	if len(left) > 0 {
		page += `<Contents><Key>` + left[0] + `</Key></Contents>`
	}
	_, _ = w.Write([]byte(`<ListBucketResult>` + page + `</ListBucketResult>`))
}

// A deleted template leaves no context, also where the store lists them on several pages. What was deleted before an error
// stays deleted, and the error is told.
func TestDeletePrefixReadsEveryPage(t *testing.T) {
	f := &pagedS3{keys: []string{"p/other/a.tar", "p/t/a.tar", "p/t/b.tar", "p/t/c.tar"}, refuse: map[string]bool{"GET p/t/a.tar": true}}
	srv := httptest.NewServer(f)
	defer srv.Close()
	bs, err := buildStorage(sandbox.Config{BuildStorage: sandbox.BuildStorage{Endpoint: srv.URL, Bucket: "b", AccessKey: "a", SecretKey: "s"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		refuse string
		left   string
	}{
		{"GET p/t/a.tar", "p/other/a.tar p/t/b.tar p/t/c.tar"}, // the second page
		{"DELETE p/t/b.tar", "p/other/a.tar p/t/b.tar"},
		{"", "p/other/a.tar"},
	} {
		f.refuse = map[string]bool{step.refuse: true}
		if err := bs.deletePrefix(t.Context(), "p/t/"); (err == nil) != (step.refuse == "") || strings.Join(f.keys, " ") != step.left {
			t.Errorf("refused %q: %v, left %v, want %s", step.refuse, err, f.keys, step.left)
		}
	}
	none := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`<Error><Code>NoSuchBucket</Code></Error>`))
	}))
	defer none.Close()
	if bs, err = buildStorage(sandbox.Config{BuildStorage: sandbox.BuildStorage{Endpoint: none.URL, Bucket: "b", AccessKey: "a", SecretKey: "s"}}); err != nil {
		t.Fatal(err)
	}
	if err := bs.deletePrefix(t.Context(), "p/t/"); err != nil {
		t.Errorf("a bucket that is not there holds a template back: %v", err)
	}
}

func TestLimitedReaderRefusesLongBodies(t *testing.T) {
	lr := &limitedReader{r: strings.NewReader("12345"), n: 4}
	if _, err := io.ReadAll(lr); err != errContextTooLarge {
		t.Fatalf("over the limit: %v", err)
	}
	lr = &limitedReader{r: strings.NewReader("1234"), n: 4}
	if b, err := io.ReadAll(lr); err != nil || string(b) != "1234" {
		t.Fatalf("at the limit: %q %v", b, err)
	}
}

func TestConsoleView(t *testing.T) {
	now := time.Now().UTC()
	tpl := &sandboxTemplateDoc{ID: tTpl, Name: "app", CPU: 2, MemoryGiB: 2, Tags: map[string]string{"default": "b2", "v1": "b1"},
		Builds: []templateBuild{{BuildID: "b1", Status: sandbox.BuildReady, CreatedAt: &now}, {BuildID: "b2", Status: sandbox.BuildError, Reason: "a build step failed (exit 1)", CreatedAt: &now}}}
	v := consoleView(tpl)
	if v.Status != sandbox.BuildError || !v.Ready || len(v.Builds) != 2 || v.Builds[0].BuildID != "b2" || v.Builds[1].Tags[0] != "v1" {
		t.Fatalf("view %+v", v)
	}
}

// A request that read a template before the job wrote its sandbox provider does not take that away again when it saves.
func TestMergeConcurrentKeepsTheProvider(t *testing.T) {
	doc := &sandboxTemplateDoc{ID: "t"}
	mergeConcurrent(doc, &sandboxTemplateDoc{ID: "t", ServiceID: "sbx"})
	if doc.ServiceID != "sbx" {
		t.Fatalf("on %q", doc.ServiceID)
	}
}

// A replacement of a named snapshot finishes while a request holds an older copy: the save keeps the new image with its
// own size, whether that copy knew the build or not. A build requested under the name brings its own CPU and memory.
func TestMergeConcurrentKeepsTheSizeOfAFinishedSnapshot(t *testing.T) {
	old := templateBuild{BuildID: "old", Status: sandbox.BuildReady, Image: "old"}
	next := templateBuild{BuildID: "next", Status: sandbox.BuildReady, Image: "new", Size: &snapshotSize{CPU: 1, MemoryGiB: 2}}
	building := next
	building.Status, building.Image = sandbox.BuildBuilding, ""
	for name, c := range map[string]struct {
		builds      []templateBuild
		cpu, memory int // as the request saves them
		want        [2]int
	}{
		"read while it was built": {[]templateBuild{old, building}, 4, 8, [2]int{1, 2}},
		"read before it began":    {[]templateBuild{old}, 4, 8, [2]int{1, 2}},
		"a build is requested":    {[]templateBuild{old, {BuildID: "asked", Status: sandbox.BuildWaiting}}, 3, 6, [2]int{3, 6}},
	} {
		t.Run(name, func(t *testing.T) {
			cur := &sandboxTemplateDoc{Kind: "snapshot", CPU: 1, MemoryGiB: 2, Tags: map[string]string{"default": "next"}, Builds: []templateBuild{old, next}}
			stale := &sandboxTemplateDoc{Kind: "snapshot", CPU: c.cpu, MemoryGiB: c.memory, GPU: &sandbox.GPURequest{Model: "nvidia-3090", Count: 1},
				Tags: map[string]string{"default": "old", "extra": "old"}, Builds: c.builds}
			mergeConcurrent(stale, cur)
			if b := stale.defaultBuild(); b == nil || b.Image != "new" || stale.Tags["extra"] != "old" {
				t.Errorf("default build %+v, tags %v", b, stale.Tags)
			}
			if [2]int{stale.CPU, stale.MemoryGiB} != c.want || stale.GPU != nil {
				t.Errorf("size %d CPU, %d GiB, GPU %+v", stale.CPU, stale.MemoryGiB, stale.GPU)
			}
		})
	}
}
