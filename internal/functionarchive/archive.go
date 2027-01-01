// Package functionarchive stages one GitHub tarball in a fresh build workspace.
// It never runs repository code or forwards credentials or redirects.
package functionarchive

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"
	"time"
	"unicode"
)

const maxBytes = int64(1 << 30)
const maxEntries = 100_000
const maxName = 4096

var invalid = errors.New("invalid or oversized source archive")

func ValidURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && len(s) <= 8192 && u.Scheme == "https" && u.Host == "codeload.github.com" && u.User == nil && u.Fragment == "" && u.Path != "" && strings.IndexFunc(s, unicode.IsControl) < 0
}
func ValidPath(s string) bool {
	return len(s) <= 512 && s != "." && fs.ValidPath(s) && !strings.Contains(s, `\`) && strings.IndexFunc(s, unicode.IsControl) < 0
}

// Fetch stages a source that must hold the named Dockerfile.
func Fetch(ctx context.Context, link, workspace, rootDir, dockerfile string) error {
	if !ValidPath(dockerfile) {
		return invalid
	}
	return fetch(ctx, link, workspace, rootDir, dockerfile)
}

// FetchBuildpacks stages a source that needs no Dockerfile, only the context directory.
func FetchBuildpacks(ctx context.Context, link, workspace, rootDir string) error {
	return fetch(ctx, link, workspace, rootDir, "")
}

func fetch(ctx context.Context, link, workspace, rootDir, dockerfile string) error {
	if !ValidURL(link) {
		return invalid
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil {
		return invalid
	}
	req.Header.Set("Accept-Encoding", "identity")
	// Never pick up proxy credentials, cookies, or environment proxy settings.
	client := http.Client{Transport: &http.Transport{DisableCompression: true}, Timeout: 4 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer client.CloseIdleConnections()
	resp, err := client.Do(req)
	if err != nil {
		return errors.New("source archive unavailable")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.ContentLength > maxBytes {
		return errors.New("source archive unavailable or too large")
	}
	return extract(resp.Body, workspace, rootDir, dockerfile, maxBytes, maxEntries)
}

// extract requires a regular dockerfile under rootDir or, when dockerfile is empty, that rootDir is a directory.
func extract(src io.Reader, workspace, rootDir, dockerfile string, limit int64, entries int) error {
	if rootDir != "" && !ValidPath(rootDir) || dockerfile != "" && !ValidPath(dockerfile) {
		return invalid
	}
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return err
	}
	defer root.Close()
	// Mount a fresh emptyDir; Mkdir (not MkdirAll) forbids stale files or links.
	if err = root.Mkdir("source", 0755); err != nil {
		return invalid
	}
	// fsGroup makes the volume setgid; the exported image must not inherit that bit from the source.
	if dockerfile == "" && root.Chmod("source", 0755) != nil {
		return invalid
	}
	dst, err := root.OpenRoot("source")
	if err != nil {
		return invalid
	}
	defer dst.Close()
	compressed := &io.LimitedReader{R: src, N: limit + 1}
	gz, err := gzip.NewReader(compressed)
	if err != nil {
		return invalid
	}
	defer gz.Close()
	expanded := &io.LimitedReader{R: gz, N: limit + 1}
	tr := tar.NewReader(expanded)
	prefix := ""
	var links []string
	for count := 0; ; count++ {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil || count >= entries {
			return invalid
		}
		if h.Typeflag == tar.TypeXGlobalHeader {
			continue // GitHub's first entry: the commit id, not a file.
		}
		name := strings.TrimSuffix(h.Name, "/")
		// Git allows backslashes and control characters in names; os.Root confines every write.
		if len(name) > maxName || !fs.ValidPath(name) {
			return invalid
		}
		first, rel, sub := strings.Cut(name, "/")
		if prefix == "" {
			prefix = first
		}
		if first != prefix {
			return invalid
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if sub {
				if err := dst.MkdirAll(rel, 0755); err != nil {
					return invalid
				}
			}
		case tar.TypeReg:
			if !sub || h.Size < 0 || h.Size > expanded.N || len(h.PAXRecords) > 0 && h.PAXRecords["GNU.sparse.map"] != "" {
				return invalid
			}
			if err := dst.MkdirAll(path.Dir(rel), 0755); err != nil {
				return invalid
			}
			mode := fs.FileMode(0644)
			if h.Mode&0111 != 0 {
				mode = 0755
			}
			f, err := dst.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
			if err != nil {
				return invalid
			}
			_, writeErr := io.CopyN(f, tr, h.Size)
			closeErr := f.Close()
			if writeErr != nil || closeErr != nil {
				return invalid
			}
		case tar.TypeSymlink:
			if !sub || dst.MkdirAll(path.Dir(rel), 0755) != nil || dst.Symlink(h.Linkname, rel) != nil {
				return invalid
			}
			links = append(links, rel)
		default:
			return invalid // No hard links, devices, or FIFOs.
		}
	}
	// Read through the gzip checksum and final tar padding under the same limits.
	if _, err = io.Copy(io.Discard, expanded); err != nil || compressed.N <= 0 || expanded.N <= 0 {
		return invalid
	}
	// A link may dangle (into a submodule, for example), but os.Root must not see it leave the source.
	for _, link := range links {
		if _, err := dst.Stat(link); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return invalid
		}
	}
	if dockerfile == "" {
		// Not a link: the exporter would put only the link in the image, and the build would seem good.
		if st, err := dst.Lstat(path.Join(".", rootDir)); err != nil || !st.IsDir() {
			return invalid
		}
		return nil
	}
	st, err := dst.Stat(path.Join(rootDir, dockerfile))
	if err != nil || !st.Mode().IsRegular() {
		return invalid
	}
	return nil
}
