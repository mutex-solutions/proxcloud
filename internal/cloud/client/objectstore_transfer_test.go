package client

import (
	"context"
	"encoding/xml"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// keyStore is an S3 bucket b1 that holds only names. ignorePrefix lists every key whatever prefix is asked for.
type keyStore struct {
	mu           sync.Mutex
	keys         []string
	ignorePrefix bool
}

func (s *keyStore) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch key := strings.TrimPrefix(r.URL.Path, "/b1/"); r.Method {
	case http.MethodDelete:
		s.keys = slices.DeleteFunc(s.keys, func(k string) bool { return k == key })
		w.WriteHeader(http.StatusNoContent)
	case http.MethodGet:
		type entry struct{ Key string }
		var out struct {
			XMLName  xml.Name `xml:"ListBucketResult"`
			Contents []entry
		}
		for _, k := range s.keys {
			if s.ignorePrefix || strings.HasPrefix(k, r.URL.Query().Get("prefix")) {
				out.Contents = append(out.Contents, entry{k})
			}
		}
		_ = xml.NewEncoder(w).Encode(out)
	}
}

// A name deletes that one object, a folder what is under it, and no name nothing.
func TestDeleteBucketObjectTakesOnlyWhatIsNamed(t *testing.T) {
	all := []string{"report", "report-2.txt", "report.bak", "dir", "dir/", "dir/a", "dir/b/c", "dir2/c"}
	for _, tc := range []struct {
		name         string
		ignorePrefix bool
		gone         []string
		err          error
	}{
		{name: "report", gone: []string{"report"}},
		{name: "dir", gone: []string{"dir"}},
		{name: "dir/", gone: []string{"dir/", "dir/a", "dir/b/c"}},
		{name: "dir/", ignorePrefix: true, gone: []string{"dir/", "dir/a", "dir/b/c"}},
		{name: "rep"},
		{name: "/"},
		{name: "", err: ErrObjectName},
	} {
		s := &keyStore{keys: slices.Clone(all), ignorePrefix: tc.ignorePrefix}
		srv := httptest.NewServer(s)
		err := newTestCeph(t, srv.URL, true).DeleteBucketObject(t.Context(), "b1", tc.name)
		srv.Close()
		want := slices.DeleteFunc(slices.Clone(all), func(k string) bool { return slices.Contains(tc.gone, k) })
		if !errors.Is(err, tc.err) || !slices.Equal(s.keys, want) {
			t.Errorf("delete %q: %v, left %v, want %v", tc.name, err, s.keys, want)
		}
	}
}

// slowReader gives one byte after each pause.
type slowReader struct {
	left  int
	pause time.Duration
}

func (r *slowReader) Read(p []byte) (int, error) {
	if r.left == 0 {
		return 0, io.EOF
	}
	time.Sleep(r.pause)
	r.left--
	p[0] = 'x'
	return 1, nil
}

// An object takes as long as the slower side of the transfer needs: neither the client's limit for a request nor the
// store's idle time counts it. A store that stops answering still ends it.
func TestObjectTransferHasNoTotalLimit(t *testing.T) {
	was := storeIdle
	storeIdle = 400 * time.Millisecond
	t.Cleanup(func() { storeIdle = was })
	hang := make(chan struct{})
	var got int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/hang") {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Length", "2")
			if r.Method == http.MethodGet {
				_, _ = io.WriteString(w, "x")
				_ = http.NewResponseController(w).Flush()
			}
			<-hang
			return
		}
		if r.Method == http.MethodPut {
			b, _ := io.ReadAll(r.Body)
			got = len(b)
			return
		}
		for range 8 {
			_, _ = io.WriteString(w, "x")
			_ = http.NewResponseController(w).Flush()
			time.Sleep(100 * time.Millisecond)
		}
	}))
	defer srv.Close()
	defer close(hang)
	cc := newTestCeph(t, srv.URL, true)
	cephOf(cc).http.Timeout = 300 * time.Millisecond

	if err := cc.UploadBucketObject(t.Context(), "b1", "slow", "", 2, &slowReader{2, 600 * time.Millisecond}); err != nil || got != 2 {
		t.Fatalf("slow upload: %v, the store has %d bytes", err, got)
	}
	data, _, err := cc.DownloadObject(t.Context(), "b1", "slow")
	if err != nil || len(data) != 8 {
		t.Fatalf("slow download: %v, %d bytes", err, len(data))
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	if err := cc.UploadBucketObject(ctx, "b1", "hang", "", 1, strings.NewReader("x")); !errors.Is(err, errStoreStalled) {
		t.Errorf("upload to a store that hangs: %v", err)
	}
	if _, _, err := cc.DownloadObject(ctx, "b1", "hang"); !errors.Is(err, errStoreStalled) {
		t.Errorf("download from a store that hangs: %v", err)
	}
}

// The body of an upload can be read once only, so there is no second try, which would hide the store's answer.
func TestUploadIsSentOnceAndKeepsTheStoresAnswer(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		_, _ = io.Copy(io.Discard, r.Body)
		if strings.HasSuffix(r.URL.Path, "/busy") {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, "<Error><Code>SlowDown</Code></Error>")
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, "<Error><Code>InvalidRequest</Code><Message>Bucket quota exceeded.</Message></Error>")
	}))
	defer srv.Close()
	cc := newTestCeph(t, srv.URL, true)
	if err := cc.UploadBucketObject(t.Context(), "b1", "busy", "", 1, strings.NewReader("x")); !errors.Is(err, ErrObjectStoreBusy) || calls != 1 {
		t.Errorf("busy store: %v after %d requests", err, calls)
	}
	err := cc.UploadBucketObject(t.Context(), "b1", "full", "", 1, strings.NewReader("x"))
	if status, _ := StoreRefusal(err); status != http.StatusConflict {
		t.Errorf("over the quota: %v", err)
	}
}
