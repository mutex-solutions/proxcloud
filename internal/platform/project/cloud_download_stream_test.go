package project

import (
	"io"
	"mime"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mutex-solutions/proxcloud/internal/cloud/client"
)

// countingBody counts the reads of an object's body.
type countingBody struct {
	r      io.Reader
	reads  int
	closed bool
}

func (b *countingBody) Read(p []byte) (int, error) { b.reads++; return b.r.Read(p) }
func (b *countingBody) Close() error               { b.closed = true; return nil }

// flushWriter records how much of the body had been read when the first bytes were written to the client.
type flushWriter struct {
	*httptest.ResponseRecorder
	body         *countingBody
	readsAtWrite int
}

func (w *flushWriter) Write(p []byte) (int, error) {
	if w.readsAtWrite == 0 {
		w.readsAtWrite = w.body.reads
	}
	return w.ResponseRecorder.Write(p)
}

// An object goes to the client as it is read from the store, with its length when the store said it.
func TestStreamObject(t *testing.T) {
	const size = 4 << 20
	body := &countingBody{r: io.LimitReader(strings.NewReader(strings.Repeat("x", size)), size)}
	w := &flushWriter{ResponseRecorder: httptest.NewRecorder(), body: body}
	streamObject(w, &client.ObjectStream{Body: body, ContentType: "video/mp4", Size: size}, "films/a b.mp4")
	if w.Body.Len() != size {
		t.Fatalf("wrote %d bytes, want %d", w.Body.Len(), size)
	}
	if got := w.Header().Get("Content-Length"); got != "4194304" {
		t.Fatalf("Content-Length = %q", got)
	}
	if w.Header().Get("Content-Type") != "video/mp4" || w.Header().Get("Content-Disposition") != `attachment; filename="a b.mp4"` {
		t.Fatalf("headers = %v", w.Header())
	}
	if w.readsAtWrite != 1 || body.reads < 3 {
		t.Fatalf("the first write came after %d of %d reads: the object was held in memory first", w.readsAtWrite, body.reads)
	}

	rec := httptest.NewRecorder()
	streamObject(rec, &client.ObjectStream{Body: io.NopCloser(strings.NewReader("abc")), ContentType: "text/plain", Size: -1}, "a.txt")
	if _, set := rec.Header()["Content-Length"]; set || rec.Body.String() != "abc" {
		t.Fatalf("an object of unknown size: headers %v body %q", rec.Header(), rec.Body.String())
	}

	for _, name := range []string{"x;filename=y.exe", "grüße.txt", `q"x\y.txt`} {
		rec := httptest.NewRecorder()
		streamObject(rec, &client.ObjectStream{Body: io.NopCloser(strings.NewReader("")), Size: 0}, "dir/"+name)
		header := rec.Header().Get("Content-Disposition")
		if kind, params, err := mime.ParseMediaType(header); err != nil || kind != "attachment" || params["filename"] != name {
			t.Errorf("%q: header %q is read as %v, %v", name, header, params, err)
		}
	}
}
