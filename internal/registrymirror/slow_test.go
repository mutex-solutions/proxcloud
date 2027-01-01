package registrymirror

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mutex-solutions/proxcloud/internal/cloud/registry"
)

type tripper func(*http.Request) *http.Response

func (f tripper) RoundTrip(r *http.Request) (*http.Response, error) {
	if res := f(r); res != nil {
		res.Request = r
		return res, nil
	}
	<-r.Context().Done()
	return nil, r.Context().Err()
}

// answer is a response whose body is what send writes; like a real one it ends with the request's context.
func answer(r *http.Request, status int, send func(io.Writer)) *http.Response {
	in, out := io.Pipe()
	context.AfterFunc(r.Context(), func() { out.CloseWithError(r.Context().Err()) })
	go func() { send(out); out.Close() }()
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: in, ContentLength: -1}
}

func pace(t *testing.T, stall, grace time.Duration) {
	s, g := sourceStall, sourceGrace
	t.Cleanup(func() { sourceStall, sourceGrace = s, g })
	sourceStall, sourceGrace = stall, grace
}

// Sources that go silent, or only trickle, give all of the site's slots back, so another project's first pull is served.
func TestMirrorSlowSourceFreesItsSlot(t *testing.T) {
	manifest := sum([]byte("manifest"))
	silent := func(w io.Writer, gone <-chan struct{}) { io.WriteString(w, "{"); <-gone }
	trickle := func(w io.Writer, gone <-chan struct{}) {
		for {
			if _, err := io.WriteString(w, " "); err != nil {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	for _, tc := range []struct {
		name         string
		stall, grace time.Duration
		token        bool // the slow answer is the token's, not the manifest's
		send         func(io.Writer, <-chan struct{})
	}{
		{"silent manifest", 50 * time.Millisecond, time.Hour, false, silent},
		{"trickling manifest", time.Hour, 50 * time.Millisecond, false, trickle},
		{"silent token", 50 * time.Millisecond, time.Hour, true, silent},
		{"no answer", 50 * time.Millisecond, time.Hour, false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pace(t, tc.stall, tc.grace)
			w := testWorker(t, 1<<20, func(out http.ResponseWriter, _ *http.Request) { out.WriteHeader(404) })
			w.public.Transport = tripper(func(r *http.Request) *http.Response {
				empty := func(status int) *http.Response { return answer(r, status, func(io.Writer) {}) }
				if strings.Contains(r.URL.Path, "/other/") {
					return empty(404)
				}
				if tc.token && r.URL.Path != "/token" {
					res := empty(401)
					res.Header.Set("WWW-Authenticate", `Bearer realm="https://ghcr.io/token",service="ghcr.io"`)
					return res
				}
				if r.Method == "HEAD" {
					res := empty(200)
					res.Header.Set("Docker-Content-Digest", manifest)
					return res
				}
				if tc.send == nil {
					return nil
				}
				return answer(r, 200, func(out io.Writer) { tc.send(out, r.Context().Done()) })
			})
			start := time.Now()
			var wg sync.WaitGroup
			for i := range 8 {
				wg.Go(func() {
					if got := resolve(w, fmt.Sprintf("p%d/mirror/ghcr.io/team/app%d", i/2, i)); got != 503 {
						t.Errorf("slow source: %d", got)
					}
				})
			}
			wg.Wait()
			if took := time.Since(start); took > 10*time.Second {
				t.Fatalf("the slots were held for %v", took)
			}
			if len(w.running) != 0 || w.paused["p0/ghcr.io"].status != 503 {
				t.Errorf("running %d, paused %+v", len(w.running), w.paused)
			}
			if got := resolve(w, "p9/mirror/ghcr.io/other/app"); got != 404 {
				t.Errorf("another project's pull: %d", got)
			}
		})
	}
}

// The grace is one for the whole copy: many answers that are each only a little late do not add up to an hour.
func TestMirrorGraceIsPerCopy(t *testing.T) {
	pace(t, time.Hour, 200*time.Millisecond)
	w := testWorker(t, 1, nil)
	w.public.Transport = tripper(func(r *http.Request) *http.Response {
		time.Sleep(20 * time.Millisecond)
		return answer(r, 200, func(out io.Writer) { io.WriteString(out, "x") })
	})
	j := &copyJob{worker: w, ctx: t.Context(), req: registry.MirrorRequest{Repository: testRepo, Tag: "v1"}, source: "https://ghcr.io/v2/team/app/"}
	for i := range 50 {
		res, status := j.read("GET", "blobs/x")
		if status == 200 {
			_, err := io.ReadAll(res.Body)
			res.Body.Close()
			if err == nil {
				continue
			}
		}
		if i < 2 || !j.slow.Load() {
			t.Fatalf("ended after %d answers, slow %v", i, j.slow.Load())
		}
		return
	}
	t.Fatal("50 late answers passed")
}

// A cut layer starts again from zero, so a slow link that keeps sending has to get a large one through in one copy.
func TestMirrorSlowLinkFinishesLargeLayer(t *testing.T) {
	const size = 1 << 30
	for _, tc := range []struct {
		perSecond int
		done      bool
	}{{512 << 10, true}, {64 << 10, false}} {
		t.Run(fmt.Sprintf("%d KiB a second", tc.perSecond>>10), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := testWorker(t, 1, nil)
				w.public.Transport = tripper(func(r *http.Request) *http.Response {
					return answer(r, 200, func(out io.Writer) {
						chunk := make([]byte, tc.perSecond)
						tick := time.NewTicker(time.Second)
						defer tick.Stop()
						for sent := 0; sent < size; sent += len(chunk) {
							select {
							case <-r.Context().Done():
								return
							case <-tick.C:
							}
							if _, err := out.Write(chunk); err != nil {
								return
							}
						}
					})
				})
				ctx, cancel := context.WithTimeout(t.Context(), time.Hour) // as Worker.run gives a copy
				defer cancel()
				j := &copyJob{worker: w, ctx: ctx, source: "https://ghcr.io/v2/team/app/"}
				res, status := j.read("GET", "blobs/x")
				if status != 200 {
					t.Fatal(status)
				}
				defer res.Body.Close()
				n, err := io.Copy(io.Discard, res.Body)
				if done := err == nil && n == size; done != tc.done || j.slow.Load() == tc.done {
					t.Fatalf("%d of %d bytes, slow %v: %v", n, size, j.slow.Load(), err)
				}
			})
		})
	}
}
