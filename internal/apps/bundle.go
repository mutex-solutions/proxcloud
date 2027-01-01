package apps

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

type Bundle struct {
	Manifest Manifest
	Digest   string
	Archive  []byte
	Icon     string // base64 SVG for an image, not inline markup
}

const (
	maxFiles  = 64
	maxFile   = 64 << 10
	maxBundle = 256 << 10
	// One 512-byte header and at most one block of padding per file, plus the tar end marker.
	maxTar = maxBundle + (maxFiles+1)*1024
)

type contents struct {
	files map[string][]byte
	size  int64
}

func (c *contents) add(name string, size int64, src io.Reader) error {
	if !fs.ValidPath(name) || name == "." || strings.Contains(name, `\`) || strings.ContainsFunc(name, unicode.IsControl) {
		return errors.New("bundle: invalid relative file name")
	}
	if _, ok := c.files[name]; ok {
		return fmt.Errorf("%s: duplicate file", name)
	}
	if len(c.files) >= maxFiles || size < 0 || size > maxFile || c.size+size > maxBundle {
		return fmt.Errorf("%s: limit of 64 files, 64 KiB per file and 256 KiB per app", name)
	}
	data := make([]byte, size)
	if _, err := io.ReadFull(src, data); err != nil {
		return fmt.Errorf("%s: incomplete file", name)
	}
	if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
		return fmt.Errorf("%s: expected UTF-8 text", name)
	}
	c.files[name] = data
	c.size += size
	return nil
}

func (c *contents) bundle(dir string, archive []byte) (*Bundle, error) {
	m, err := parse(c.files["app.yaml"])
	if err != nil {
		return nil, err
	}
	if dir != "" && dir != m.Name {
		return nil, errors.New("name: must match the app directory")
	}
	for _, r := range m.Roles {
		for _, script := range []string{r.Name + "/apply", r.Name + "/health"} {
			line, _, _ := bytes.Cut(c.files[script], []byte("\n"))
			if string(line) != "#!/bin/sh" && string(line) != "#!/bin/bash" {
				return nil, fmt.Errorf("%s: required script must start with #!/bin/sh or #!/bin/bash", script)
			}
		}
	}
	for name := range c.files {
		if name == "app.yaml" || name == "icon.svg" {
			continue
		}
		role, _, sub := strings.Cut(name, "/")
		if !sub || !slices.ContainsFunc(m.Roles, func(r Role) bool { return role == r.Name }) {
			return nil, fmt.Errorf("%s: app files belong in a role directory", name)
		}
	}
	if archive == nil {
		archive, err = c.pack()
		if err != nil {
			return nil, err
		}
	}
	return &Bundle{Manifest: m, Archive: archive, Digest: fmt.Sprintf("%x", sha256.Sum256(archive)), Icon: base64.StdEncoding.EncodeToString(c.files["icon.svg"])}, nil
}

func mode(name string) int64 {
	_, file, _ := strings.Cut(name, "/")
	if file == "apply" || file == "health" {
		return 0700
	}
	return 0600
}

func (c *contents) pack() ([]byte, error) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, name := range slices.Sorted(maps.Keys(c.files)) {
		data := c.files[name]
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: mode(name), Size: int64(len(data)), Format: tar.FormatUSTAR}); err != nil {
			return nil, fmt.Errorf("%s: not a valid USTAR file name", name)
		}
		if _, err := tw.Write(data); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	if err := gz.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// Load checks every directory, including those not offered at a site.
func Load(fsys fs.FS) (map[string]*Bundle, error) {
	entries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return nil, err
	}
	out := map[string]*Bundle{}
	for _, e := range entries {
		dir := e.Name()
		if dir == "embed.go" && e.Type().IsRegular() {
			continue
		}
		if !e.IsDir() || !namePattern.MatchString(dir) {
			return nil, fmt.Errorf("%s: expected an app directory named [a-z][a-z0-9-]{1,30}", dir)
		}
		c := contents{files: map[string][]byte{}}
		err := fs.WalkDir(fsys, dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			if !d.Type().IsRegular() {
				return fmt.Errorf("%s: expected a regular file", path)
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			file, err := fsys.Open(path)
			if err != nil {
				return err
			}
			defer file.Close()
			return c.add(strings.TrimPrefix(path, dir+"/"), info.Size(), file)
		})
		if err != nil {
			return nil, err
		}
		out[dir], err = c.bundle(dir, nil)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", dir, err)
		}
	}
	return out, nil
}

// Open checks stored bytes before they can be sent to a guest. Bound tar metadata
// as well as file contents, and verify the gzip checksum and end of stream.
func Open(archive []byte) (*Bundle, error) {
	invalid := errors.New("bundle: invalid or oversized archive")
	src := bytes.NewReader(archive)
	gz, err := gzip.NewReader(src)
	if err != nil {
		return nil, invalid
	}
	defer gz.Close()
	gz.Multistream(false)
	limited := &io.LimitedReader{R: gz, N: maxTar + 1}
	tr := tar.NewReader(limited)
	c := contents{files: map[string][]byte{}}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil || h.Format != tar.FormatUSTAR || h.Typeflag != tar.TypeReg || h.Mode != mode(h.Name) {
			return nil, invalid
		}
		if err := c.add(h.Name, h.Size, tr); err != nil {
			return nil, err
		}
	}
	if n, err := io.Copy(io.Discard, limited); err != nil || n != 0 || limited.N == 0 || src.Len() != 0 {
		return nil, invalid
	}
	return c.bundle("", archive)
}
