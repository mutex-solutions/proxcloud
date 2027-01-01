//go:build integration

package project

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/function"
	"github.com/mutex-solutions/proxcloud/internal/cloud/registry"
	"github.com/mutex-solutions/proxcloud/internal/cloud/sandbox"
	"github.com/mutex-solutions/proxcloud/internal/pgdoc"
	"github.com/mutex-solutions/proxcloud/internal/platform/externalservice"
)

type functionBuildRegistryFake struct {
	tags      map[string]map[string]string
	manifests map[string]bool
	fail      string
	stall     func(*http.Request) bool
}

func (f *functionBuildRegistryFake) add(repo, tag, digest string) {
	if f.tags[repo] == nil {
		f.tags[repo] = map[string]string{}
	}
	f.tags[repo][tag], f.manifests[repo+"@"+digest] = digest, true
}

func (f *functionBuildRegistryFake) RoundTrip(q *http.Request) (*http.Response, error) {
	// Tags are read concurrently, but only after the listing request, and
	// every mutation happens between reads in these reconciliation passes.
	w := httptest.NewRecorder()
	path := strings.TrimPrefix(q.URL.Path, "/v2/")
	repo, ref, manifest := strings.Cut(path, "/manifests/")
	switch {
	case f.stall != nil && f.stall(q):
		<-q.Context().Done()
		return nil, q.Context().Err()
	case f.fail == q.Method+" "+path:
		w.WriteHeader(http.StatusServiceUnavailable)
	case q.Method == http.MethodGet && strings.HasSuffix(path, "/tags/list"):
		repo = strings.TrimSuffix(path, "/tags/list")
		tags := []string{}
		for tag := range f.tags[repo] {
			tags = append(tags, tag)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"name": repo, "tags": tags})
	case manifest && q.Method == http.MethodHead:
		digest := f.tags[repo][ref]
		if digestRe.MatchString(ref) {
			digest = ref
		}
		if f.manifests[repo+"@"+digest] {
			w.Header().Set("Docker-Content-Digest", digest)
		} else {
			w.WriteHeader(http.StatusNotFound)
		}
	case manifest && q.Method == http.MethodDelete:
		if digestRe.MatchString(ref) {
			delete(f.manifests, repo+"@"+ref)
			for tag, digest := range f.tags[repo] {
				if digest == ref {
					delete(f.tags[repo], tag)
				}
			}
		} else {
			delete(f.tags[repo], ref)
		}
		w.WriteHeader(http.StatusAccepted)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
	return w.Result(), nil
}

func TestRegistryCleanupRequiresCompleteTagList(t *testing.T) {
	e := newFnEnv(t)
	const host, repo = "registry.example.invalid", "p/image"
	digest := fmt.Sprintf("sha256:%064x", 1)
	f := &functionBuildRegistryFake{tags: map[string]map[string]string{}, manifests: map[string]bool{}}
	f.add(repo, "retagged", digest)
	for _, listing := range []struct {
		name, link string
		status     int
	}{
		{repo, `</v2/p/image/tags/list?last=old>; rel="next"`, http.StatusOK},
		{"p/another-image", "", http.StatusOK},
		{"", "", http.StatusNotFound},
	} {
		c := registryCleanup{ID: pgdoc.NewID(), ProjectID: "p", Repository: repo, Digests: []string{digest}}
		if err := e.h.registryCleanups().Upsert(e.ctx, c.ID, &c); err != nil {
			t.Fatal(err)
		}
		reg := &ociRegistry{base: "https://" + host, http: &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path != "/v2/"+repo+"/tags/list" {
				return f.RoundTrip(req)
			}
			w := httptest.NewRecorder()
			if listing.link != "" {
				w.Header().Set("Link", listing.link)
			}
			w.WriteHeader(listing.status)
			_ = json.NewEncoder(w).Encode(map[string]any{"name": listing.name, "tags": []string{}})
			return w.Result(), nil
		})}}
		if deleted, err := e.h.cleanRegistryImage(e.ctx, reg, host, &c); deleted || err == nil || !f.manifests[repo+"@"+digest] {
			t.Fatalf("inconclusive listing was used for deletion: %+v, deleted %t, error %v", listing, deleted, err)
		}
		if found, err := e.h.registryCleanups().Exists(e.ctx, pgdoc.M{"_id": c.ID}); err != nil || !found {
			t.Fatalf("retry was lost: %t, %v", found, err)
		}
		reg.http.Transport = f
		if deleted, err := e.h.cleanRegistryImage(e.ctx, reg, host, &c); err != nil || deleted || !f.manifests[repo+"@"+digest] {
			t.Fatalf("complete listing did not preserve the retagged manifest: %t, %v", deleted, err)
		}
	}
}

func TestFunctionBuildRegistryCleanup(t *testing.T) {
	e := newFnEnv(t)
	must := func(t *testing.T, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const service, project = "build-reg", "p"
	const host = "builds.example.net"
	fnID := function.NewID()
	f := &functionBuildRegistryFake{tags: map[string]map[string]string{}, manifests: map[string]bool{}}
	_, key, err := ed25519.GenerateKey(nil)
	must(t, err)
	der, err := x509.MarshalPKCS8PrivateKey(key)
	must(t, err)
	secret := e.h.esSvc.EncryptSecret(pgdoc.M{"signingKey": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})),
		"pullKey": base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))})
	must(t, e.db.C("externalService").Upsert(e.ctx, service, &externalservice.ExternalService{ID: service, Type: externalservice.TypeCloud,
		Status: externalservice.StatusPublic, Secret: secret, Config: pgdoc.M{"provider": "registry", "platformInstallationId": "site", "registry": pgdoc.M{"host": host}}}))
	es, err := e.h.esSvc.Get(e.ctx, service)
	must(t, err)
	restart := func() *Handler {
		h := &Handler{cloud: e.h.cloud, esSvc: e.h.esSvc, fns: e.h.fns, fnDeps: e.h.fnDeps}
		h.SetRegistryHTTPForTest(&http.Client{Transport: f})
		return h
	}
	h := restart()
	old := time.Now().UTC().Truncate(time.Microsecond).Add(-time.Hour)
	makeBuild := func(seq int, state functionBuildState) buildRecord {
		a := buildAttempt{ID: pgdoc.NewID(), DispatchedAt: old, EndedAt: &old, PodUID: "pod"}
		b := buildRecord{buildView: buildView{ID: pgdoc.NewID(), State: state}, ProjectID: project, FunctionID: fnID,
			RegistryID: service, RegistryHost: host, Attempts: []buildAttempt{a}, LastAttempt: &old}
		digest := fmt.Sprintf("sha256:%064x", seq)
		f.add(b.repository(), functionBuildTag(a.ID), digest)
		if state != functionBuildFailed { // the abandoned push has no observed digest
			b.Digest, b.Attempts[0].Digest = digest, digest
		}
		must(t, h.buildStore().Upsert(e.ctx, b.ID, &b))
		return b
	}
	waiting := makeBuild(101, functionBuildBuilt)
	abandoned := makeBuild(102, functionBuildFailed)
	repo := waiting.repository()
	attempt := func(b buildRecord) string { return functionBuildTag(b.Attempts[0].ID) }
	dep := functionDeployment{ID: pgdoc.NewID(), BuildID: waiting.ID, ProjectID: project, FunctionID: fnID, RegistryID: service,
		State: depDeploying, Pinning: true, Snapshot: function.Snapshot{Image: waiting.digestImage()}}
	must(t, h.fnDeps.Upsert(e.ctx, dep.ID, &dep))
	abandonedDigest := f.tags[repo][attempt(abandoned)]
	f.fail = "DELETE " + repo + "/manifests/" + attempt(abandoned)
	h.retireFunctionBuildTags(e.ctx)
	if f.tags[repo][attempt(waiting)] != waiting.Digest || f.tags[repo][attempt(abandoned)] != abandonedDigest {
		t.Fatal("waiting or failed-to-delete attempt tag did not survive")
	}
	count, err := h.functionBuildCleanups().Count(e.ctx, pgdoc.M{"repository": repo})
	must(t, err)
	if count != 1 {
		t.Fatalf("candidate count before retry = %d, want 1", count)
	}
	// A stale cleanup candidate for the same digest must not win over a
	// waiting build, even if the registry has already lost its attempt tag.
	must(t, h.queueFunctionBuildImage(e.ctx, project, service, host, repo, waiting.Digest))
	delete(f.tags[repo], attempt(waiting))
	must(t, h.finishRegistryCleanups(e.ctx, es))
	if !f.manifests[repo+"@"+waiting.Digest] {
		t.Fatal("digest cleanup removed a waiting build's image")
	}
	f.add(repo, attempt(waiting), waiting.Digest)
	waiting.State, waiting.DeploymentID = functionBuildDeploying, dep.ID
	must(t, h.buildStore().Upsert(e.ctx, waiting.ID, &waiting))
	h = restart()
	h.retireFunctionBuildTags(e.ctx)
	if f.tags[repo][attempt(waiting)] != waiting.Digest {
		t.Fatal("deployment without a durable pin lost its attempt tag")
	}
	dep.Pinning = false
	f.add(repo, pinTag(&dep), waiting.Digest)
	must(t, h.fnDeps.Upsert(e.ctx, dep.ID, &dep))
	f.fail = ""
	h.retireFunctionBuildTags(e.ctx)
	count, err = h.functionBuildCleanups().Count(e.ctx, pgdoc.M{"repository": repo})
	must(t, err)
	if count != 2 || f.tags[repo][attempt(waiting)] != "" || f.tags[repo][attempt(abandoned)] != "" || f.tags[repo][pinTag(&dep)] != waiting.Digest {
		t.Fatal("retry did not remove just the attempt tags and keep one candidate per digest")
	}

	// Even an untagged, otherwise collectible digest stays while admission
	// holds the lock or an attempt can still write to this function's repo.
	open := makeBuild(103, functionBuildBuilding)
	open.OpenAttempt, open.Attempts[0].EndedAt = open.Attempts[0].ID, nil
	must(t, h.buildStore().Upsert(e.ctx, open.ID, &open))
	must(t, h.finishRegistryCleanups(e.ctx, es))
	if !f.manifests[repo+"@"+abandonedDigest] {
		t.Fatal("deleted an image while an attempt was open")
	}
	open.OpenAttempt, open.State, open.Attempts[0].EndedAt = "", functionBuildSuperseded, &old
	must(t, h.buildStore().Upsert(e.ctx, open.ID, &open))
	release, locked, err := e.db.TryAdvisoryLock(e.ctx, "function-builds:site")
	must(t, err)
	if !locked {
		t.Fatal("could not hold the admission lock")
	}
	defer release()
	must(t, h.finishRegistryCleanups(e.ctx, es))
	if !f.manifests[repo+"@"+abandonedDigest] {
		t.Fatal("deleted a manifest while admission held the lock")
	}
	release()
	h.retireFunctionBuildTags(e.ctx)

	f.fail = "DELETE " + repo + "/manifests/" + abandonedDigest
	if err := h.finishRegistryCleanups(e.ctx, es); err == nil || !f.manifests[repo+"@"+abandonedDigest] {
		t.Fatal("failed digest delete was not reported for retry")
	}
	f.fail = ""
	h = restart()
	must(t, h.finishRegistryCleanups(e.ctx, es))
	if f.manifests[repo+"@"+abandonedDigest] || !f.manifests[repo+"@"+waiting.Digest] {
		t.Fatal("retry did not reclaim just the abandoned manifest")
	}

	// A pruned deployment seeds cleanup even if its build attempt's candidate
	// is no longer present. Keep ten, plus an older serving version.
	fn := functionDoc{ID: fnID, ProjectID: project, Spec: function.Spec{Name: "test"}, CurrentDeploymentID: "serving"}
	must(t, h.fns.Upsert(e.ctx, fnID, &fn))
	var pruned, shared functionDeployment
	for seq := 1; seq <= keepDeployments+2; seq++ {
		id := pgdoc.NewID()
		if seq == 1 {
			id = fn.CurrentDeploymentID
		}
		digest := fmt.Sprintf("sha256:%064x", seq)
		d := functionDeployment{ID: id, ProjectID: project, FunctionID: fnID, RegistryID: service, Seq: seq, State: depActive,
			Snapshot: function.Snapshot{Image: host + "/" + repo + "@" + digest}}
		f.add(repo, pinTag(&d), digest)
		must(t, h.fnDeps.Upsert(e.ctx, d.ID, &d))
		if seq == 2 {
			pruned = d
		}
	}
	shared = pruned
	shared.ID, shared.FunctionID = pgdoc.NewID(), function.NewID()
	other := functionDoc{ID: shared.FunctionID, ProjectID: project, Host: "other", Spec: function.Spec{Name: "other"}}
	must(t, h.fns.Upsert(e.ctx, other.ID, &other))
	must(t, h.fnDeps.Upsert(e.ctx, shared.ID, &shared)) // a retained reference, even without a tag
	h.pruneDeployments(e.ctx, &fn, 0)
	h.releasePins(e.ctx)
	must(t, h.finishRegistryCleanups(e.ctx, es))
	prunedDigest := fmt.Sprintf("sha256:%064x", 2)
	if f.tags[repo][pinTag(&pruned)] != "" || !f.manifests[repo+"@"+prunedDigest] {
		t.Fatal("unpin did not preserve the shared digest")
	}
	_, err = h.fnDeps.DeleteByID(e.ctx, shared.ID)
	must(t, err)
	must(t, h.finishRegistryCleanups(e.ctx, es))
	for seq := 1; seq <= keepDeployments+2; seq++ {
		if f.manifests[repo+"@"+fmt.Sprintf("sha256:%064x", seq)] != (seq != 2) {
			t.Fatalf("unexpected manifest presence for deployment %d", seq)
		}
	}

	// Same digest in another repository does not grant cleanup authority.
	for _, control := range []string{"p/ordinary", "t/p/0123456789abcdefabcd"} {
		f.add(control, "keep", waiting.Digest)
	}
	must(t, h.dropDeployments(e.ctx, pgdoc.M{"functionId": fnID}))
	_, err = h.fns.DeleteByID(e.ctx, fn.ID)
	must(t, err)
	_, err = h.buildStore().SetByID(e.ctx, waiting.ID, pgdoc.M{"state": functionBuildSuperseded}, nil)
	must(t, err)
	// Run the pre-upgrade consumer's selection and cleanup between detag and
	// unpin. Its unpin removes the pin and deployment without queueing again.
	reg, cfg, err := h.registryClient(es, registryAccess(repo, "pull", "delete"))
	must(t, err)
	var legacy []registryCleanup
	must(t, h.registryCleanups().Find(e.ctx, pgdoc.M{"serviceId": es.ID}, &legacy))
	for i := range legacy {
		_, err := h.cleanRegistryImage(e.ctx, reg, cfg.Host, &legacy[i])
		must(t, err)
	}
	must(t, reg.remove(e.ctx, repo, pinTag(&dep)))
	_, err = h.fnDeps.DeleteByID(e.ctx, dep.ID)
	must(t, err)
	h.releasePins(e.ctx)
	must(t, h.finishRegistryCleanups(e.ctx, es))
	if f.manifests[repo+"@"+waiting.Digest] || !f.manifests["p/ordinary@"+waiting.Digest] || !f.manifests["t/p/0123456789abcdefabcd@"+waiting.Digest] {
		t.Fatal("function deletion did not reclaim only its build image")
	}

	t.Run("late manifest write", func(t *testing.T) {
		late := makeBuild(104, functionBuildFailed)
		lateTag, lateDigest := attempt(late), f.tags[repo][attempt(late)]
		delete(f.tags[repo], lateTag) // the front has accepted but not finished the PUT
		at := time.Now().Add(-sandbox.BuildTimeout - registry.WritePhaseTimeout - 2*time.Minute)
		late.LastAttempt, late.Attempts[0].DispatchedAt = &at, at
		late.Attempts[0].EndedAt = new(at.Add(sandbox.BuildTimeout))
		must(t, h.buildStore().Upsert(e.ctx, late.ID, &late))
		refs, err := reg.manifestDigests(e.ctx, repo, []string{lateTag})
		must(t, err)
		if refs[0] != "" {
			t.Fatal("the in-flight PUT should not be visible yet")
		}
		must(t, h.queueFunctionBuildImage(e.ctx, project, service, host, repo, lateDigest))
		h.retireFunctionBuildTags(e.ctx)
		must(t, h.finishRegistryCleanups(e.ctx, es))
		var current buildRecord
		_, err = h.buildStore().Get(e.ctx, late.ID, &current)
		must(t, err)
		if current.AttemptTagsRetired || !f.manifests[repo+"@"+lateDigest] {
			t.Fatal("absence was treated as final while the front could still finish the PUT")
		}
		f.add(repo, lateTag, lateDigest)
		late.LastAttempt, late.Attempts[0].DispatchedAt, late.Attempts[0].EndedAt = &old, old, &old
		must(t, h.buildStore().Upsert(e.ctx, late.ID, &late))
		h.retireFunctionBuildTags(e.ctx)
		must(t, h.finishRegistryCleanups(e.ctx, es))
		if f.tags[repo][lateTag] != "" || f.manifests[repo+"@"+lateDigest] {
			t.Fatal("the late manifest was not reclaimed after the writer drained")
		}
	})

	t.Run("rotate past a slow repository after restart", func(t *testing.T) {
		slow, fast := repo, project+"/functions/"+function.NewID()
		digest := fmt.Sprintf("sha256:%064x", 105)
		f.manifests[slow+"@"+digest], f.manifests[fast+"@"+digest] = true, true
		must(t, h.queueFunctionBuildImage(e.ctx, project, service, host, slow, digest))
		must(t, h.queueFunctionBuildImage(e.ctx, project, service, host, fast, digest))
		// Only slow is unchecked, so the interrupted pass starts there.
		_, err := h.functionBuildCleanups().SetByID(e.ctx, service+"/"+fast+"@"+digest, pgdoc.M{"lastChecked": 1}, nil)
		must(t, err)
		ctx, interrupt := context.WithCancel(e.ctx)
		defer interrupt()
		f.stall = func(q *http.Request) bool {
			if q.URL.Path != "/v2/"+slow+"/tags/list" {
				return false
			}
			interrupt()
			return true
		}
		if err := h.finishRegistryCleanups(ctx, es); !errors.Is(err, context.Canceled) || !f.manifests[fast+"@"+digest] {
			t.Fatalf("first pass should stop at the slow candidate: %v", err)
		}

		h = restart()
		var fastStillPresent bool
		f.stall = func(q *http.Request) bool {
			if q.URL.Path != "/v2/"+slow+"/tags/list" {
				return false
			}
			fastStillPresent = f.manifests[fast+"@"+digest]
			return true
		}
		ctx, stop := context.WithTimeout(e.ctx, registryCleanupTimeout+5*time.Second)
		defer stop()
		if err := h.finishRegistryCleanups(ctx, es); !errors.Is(err, context.DeadlineExceeded) || ctx.Err() != nil {
			t.Fatalf("slow candidate should time out before the sweep: %v", err)
		}
		if fastStillPresent || f.manifests[fast+"@"+digest] || !f.manifests[slow+"@"+digest] {
			t.Fatal("restarted sweep did not rotate past the slow candidate")
		}
	})
}
