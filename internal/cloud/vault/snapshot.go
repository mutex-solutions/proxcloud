package vault

import (
	"context"
	"io"
	"mime"
	"net/http"
	"time"
)

const snapshotPath = "sys/storage/raft/snapshot"

// Snapshot invokes consume synchronously on a bounded stream. The caller
// must finish reading and verify the stored version before publishing it.
// An HTTP error, a truncated stream and an unchecked partial read must never
// look like a successful backup. No error from the network names the URL.
func (c *Client) Snapshot(ctx context.Context, readerToken string, maxBytes int64, consume func(io.Reader) error) error {
	if !c.validToken(readerToken) || consume == nil || maxBytes < 1 || maxBytes > 1<<42 {
		return ErrInvalid
	}
	res, err := c.raftRequest(ctx, readerToken, nil, 0)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	media, _, err := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if err != nil || media != "application/gzip" || res.ContentLength == 0 || res.ContentLength > maxBytes || res.Header.Get("Content-Encoding") != "" {
		return ErrUnavailable
	}
	stream := &snapshotStream{source: res.Body, remaining: maxBytes}
	if err := consume(stream); err != nil {
		return err
	}
	if !stream.complete || stream.remaining == maxBytes {
		return ErrUnavailable
	}
	return nil
}

// Keep premature HTTP EOF distinct from the short final buffer at a clean
// EOF. io.ReadFull returns io.ErrUnexpectedEOF for both otherwise.
type snapshotStream struct {
	source    io.Reader
	remaining int64
	complete  bool
}

func (s *snapshotStream) Read(p []byte) (int, error) {
	if s.complete {
		return 0, io.EOF
	}
	if len(p) == 0 {
		return 0, nil
	}
	if s.remaining == 0 {
		var extra [1]byte
		n, err := s.source.Read(extra[:])
		if n != 0 || err != io.EOF {
			return 0, ErrUnavailable
		}
		s.complete = true
		return 0, io.EOF
	}
	n, err := s.source.Read(p[:min(int64(len(p)), s.remaining)])
	s.remaining -= int64(n)
	if err == io.EOF {
		s.complete = true
	} else if err != nil {
		return n, ErrUnavailable
	}
	return n, err
}

// RestoreSnapshot is deliberately separate from the reader. Only a verified,
// isolated target may be given the temporary restore identity. No force route,
// redirect or retry. The caller must independently verify the resulting state.
func (c *Client) RestoreSnapshot(ctx context.Context, restoreToken string, src io.Reader, size int64) error {
	if !c.validToken(restoreToken) || src == nil || size < 1 || size > 1<<42 {
		return ErrInvalid
	}
	res, err := c.raftRequest(ctx, restoreToken, src, size)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	return nil
}

func (c *Client) raftRequest(ctx context.Context, token string, src io.Reader, size int64) (*http.Response, error) {
	method := http.MethodGet
	if src != nil {
		method = http.MethodPost
	}
	req, err := http.NewRequestWithContext(ctx, method, c.origin+snapshotPath, src)
	if err != nil {
		return nil, ErrInvalid
	}
	req.Header.Set("X-Vault-Token", token)
	if src != nil {
		req.Header.Set("Content-Type", "application/octet-stream")
		req.ContentLength = size
		req.GetBody = nil
	}
	// Retain the same pinned transport and redirect policy. The operation
	// budget is independent of the short JSON timeout and shared by no caller.
	client := *c.http
	client.Timeout = 30 * time.Minute
	res, err := client.Do(req)
	if err != nil {
		return nil, ErrUnavailable
	}
	if src == nil && res.StatusCode == 200 || src != nil && res.StatusCode == 204 {
		return res, nil
	}
	res.Body.Close()
	if res.StatusCode == 401 || res.StatusCode == 403 {
		return nil, ErrDenied
	}
	return nil, ErrUnavailable
}
