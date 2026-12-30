package vault

import (
	"bytes"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

func TestRaftRequests(t *testing.T) {
	var count atomic.Int32
	c := fake(t, func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		if r.RequestURI != "/v1/sys/storage/raft/snapshot" || len(r.Header.Values("X-Vault-Namespace")) != 0 {
			t.Error("non-root or unexpected Raft route")
		}
		switch r.Method {
		case "GET":
			if r.Header.Get("X-Vault-Token") != "reader" {
				t.Error("wrong snapshot credential")
			}
			w.Header().Set("Content-Type", "application/gzip")
			w.(http.Flusher).Flush()
			io.WriteString(w, "sealed-fixture")
		case "POST":
			body, err := io.ReadAll(r.Body)
			if err != nil || r.Header.Get("X-Vault-Token") != "restore" || r.ContentLength != 14 || len(r.TransferEncoding) != 0 || string(body) != "sealed-fixture" {
				t.Error("unexpected restore wire contract")
			}
			w.WriteHeader(204)
		default:
			t.Error("unexpected method")
		}
	})
	var buf bytes.Buffer
	err := c.Snapshot(t.Context(), "reader", 14, func(r io.Reader) error { _, err := io.Copy(&buf, r); return err })
	if err != nil || buf.Len() != 14 {
		t.Fatal("incorrect snapshot", err)
	}
	if err := c.RestoreSnapshot(t.Context(), "restore", &buf, 14); err != nil {
		t.Fatal(err)
	}
	if count.Load() != 2 {
		t.Error("unexpected retry")
	}
}

func TestRaftRefusesIncompleteOrOversizedResponses(t *testing.T) {
	for _, mode := range []string{"truncated", "chunked over limit", "empty", "unchecked", "unexpected body", "redirect", "denied"} {
		t.Run(mode, func(t *testing.T) {
			var calls atomic.Int32
			c := fake(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.Header().Set("Content-Type", "application/gzip")
				switch mode {
				case "truncated":
					w.Header().Set("Content-Length", "12")
				case "chunked over limit":
					w.(http.Flusher).Flush()
					io.WriteString(w, strings.Repeat("a", 13))
					return
				case "empty":
					return
				case "unexpected body":
					w.Header().Set("Content-Type", "application/json")
				case "redirect":
					w.Header().Set("Location", "/redirect")
					w.WriteHeader(307)
				case "denied":
					w.WriteHeader(403)
				}
				io.WriteString(w, "fixture")
			})
			err := c.Snapshot(t.Context(), "reader", 12, func(r io.Reader) error {
				if mode == "unchecked" {
					return nil
				}
				_, err := io.Copy(io.Discard, r)
				return err
			})
			if (err != ErrUnavailable && err != ErrDenied) || calls.Load() != 1 {
				t.Error("accepted partial response or followed redirect")
			}
		})
	}
}

func TestRestoreDoesNotRetryOrForce(t *testing.T) {
	var calls atomic.Int32
	c := fake(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.RequestURI != "/v1/sys/storage/raft/snapshot" {
			t.Error("unexpected restore fallback")
		}
		w.Header().Set("Location", "/another")
		w.WriteHeader(307)
	})
	if err := c.RestoreSnapshot(t.Context(), "restore", strings.NewReader("fixture"), 7); err != ErrUnavailable || calls.Load() != 1 {
		t.Error("retried restore")
	}
}
