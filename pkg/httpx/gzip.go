package httpx

import (
	"compress/gzip"
	"net/http"
	"strconv"
	"strings"
)

// GzipJSON compresses JSON answers for clients that accept gzip. Other content,
// in particular event streams, must not wait in the compressor.
func GzipJSON(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("Vary", "Accept-Encoding")
		if !acceptsGzip(r.Header.Get("Accept-Encoding")) {
			next.ServeHTTP(w, r)
			return
		}
		g := &gzipJSON{ResponseWriter: w}
		defer g.close()
		next.ServeHTTP(g, r)
	})
}

// acceptsGzip reads an Accept-Encoding header: gzip is accepted when it is named without q=0. The weight name is
// case-insensitive (RFC 9110 12.4.2), so Q=0 refuses it too.
func acceptsGzip(header string) bool {
	for _, part := range strings.Split(header, ",") {
		name, params, _ := strings.Cut(part, ";")
		if !strings.EqualFold(strings.TrimSpace(name), "gzip") {
			continue
		}
		k, q, ok := strings.Cut(strings.TrimSpace(params), "=")
		if !ok || !strings.EqualFold(k, "q") {
			return true
		}
		v, err := strconv.ParseFloat(q, 64)
		return err == nil && v > 0
	}
	return false
}

// gzipJSON compresses the answer when its Content-Type, set before the first write, is application/json. It decides
// once, at the first WriteHeader or Write. Flush and Unwrap reach the real writer, which the event stream flushes.
type gzipJSON struct {
	http.ResponseWriter
	gz      *gzip.Writer
	decided bool
}

func (g *gzipJSON) decide() {
	if g.decided {
		return
	}
	g.decided = true
	h := g.Header()
	if strings.HasPrefix(h.Get("Content-Type"), "application/json") && h.Get("Content-Encoding") == "" {
		h.Set("Content-Encoding", "gzip")
		h.Del("Content-Length")
		g.gz = gzip.NewWriter(g.ResponseWriter)
	}
}

func (g *gzipJSON) WriteHeader(code int) {
	g.decide()
	g.ResponseWriter.WriteHeader(code)
}

func (g *gzipJSON) Write(p []byte) (int, error) {
	g.decide()
	if g.gz != nil {
		return g.gz.Write(p)
	}
	return g.ResponseWriter.Write(p)
}

func (g *gzipJSON) Flush() {
	if g.gz != nil {
		_ = g.gz.Flush()
	}
	_ = http.NewResponseController(g.ResponseWriter).Flush()
}

func (g *gzipJSON) Unwrap() http.ResponseWriter { return g.ResponseWriter }

func (g *gzipJSON) close() {
	if g.gz != nil {
		_ = g.gz.Close()
	}
}
