package vault

import (
	"context"
	"io"
	"net/http"
	"regexp"
	"strings"
)

// UIRoot is the page of the browser console that OpenBao has built in.
const UIRoot = "/ui/"

// The largest file of the pinned release has less than half of this.
const maxAsset = 16 << 20

// Asset is one static file of the console. It is the same for everyone.
type Asset struct {
	Body                   []byte
	Type, Encoding, Policy string // Content-Type, Content-Encoding and Content-Security-Policy
}

var uiPath = regexp.MustCompile(`^/ui/(?:[A-Za-z0-9_-][A-Za-z0-9._-]*(?:/[A-Za-z0-9_-][A-Za-z0-9._-]*)*)?$`)

// Asset reads one file without a token or namespace. OpenBao answers its page
// for every name that is not a file.
func (c *Client) Asset(ctx context.Context, path string) (Asset, error) {
	if c == nil || c.http == nil || !uiPath.MatchString(path) {
		return Asset{}, ErrNotFound
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(c.origin, "/v1/")+path, nil)
	if err != nil {
		return Asset{}, ErrInvalid
	}
	req.Header.Set("Accept-Encoding", "gzip") // every browser reads it
	res, err := c.http.Do(req)
	if err != nil {
		return Asset{}, ErrUnavailable
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusNotFound {
		return Asset{}, ErrNotFound
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, maxAsset+1))
	h := res.Header
	if err != nil || res.StatusCode != http.StatusOK || len(body) > maxAsset || h.Get("Content-Type") == "" {
		return Asset{}, ErrUnavailable
	}
	return Asset{body, h.Get("Content-Type"), h.Get("Content-Encoding"), h.Get("Content-Security-Policy")}, nil
}
