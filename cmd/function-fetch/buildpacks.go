package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
)

const (
	maxOutputEntries = 10_000
	maxOutputJSON    = 1 << 20
)

var (
	errOutput = errors.New("invalid build output")
	digestRE  = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

// The order of the qualified builder image; change both together.
var languages = []struct{ name, version string }{
	{"go", "4.25.1"}, {"python", "2.74.0"}, {"java", "25.1.0"}, {"nodejs", "11.2.1"},
}

// A source with one of these files is never a static site, even when its language build fails.
var languageFiles = []string{
	"go.mod", "requirements.txt", "pyproject.toml", "Pipfile", "pom.xml",
	"build.gradle", "build.gradle.kts", "settings.gradle", "settings.gradle.kts", "package.json",
}

// writePlatform writes the inputs of the lifecycle that the repository must not choose, and the
// directories its non-root user has to own. base is / outside of tests; every volume is fresh.
func writePlatform(base, rootDir string) error {
	source, err := os.OpenRoot(filepath.Join(base, "workspace/source"))
	if err != nil {
		return err
	}
	defer source.Close()
	static, err := staticSite(source, rootDir)
	if err != nil {
		return err
	}
	// The run image is mounted over this directory. Made here, its parent stays writable for the exporter.
	if err := os.MkdirAll(filepath.Join(base, "out/layout.invalid/run"), 0755); err != nil {
		return err
	}
	for _, dir := range []string{"scratch/layers", "scratch/home", "scratch/tmp", "platform/env"} {
		if err := os.Mkdir(filepath.Join(base, dir), 0755); err != nil {
			return err
		}
	}
	files := map[string]string{"run.toml": "[[images]]\nimage = \"layout.invalid/run:base\"\n"}
	if static {
		files["order.toml"] = "[[order]]\n" + buildpack("web-servers", "5.1.0")
		files["env/BP_WEB_SERVER"] = "nginx"
	} else {
		var order strings.Builder
		for _, l := range languages {
			order.WriteString("[[order]]\n" + buildpack(l.name, l.version) + buildpack("procfile", "5.15.10") + "optional = true\n")
		}
		files["order.toml"] = order.String()
	}
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(base, "platform", name), []byte(text), 0644); err != nil {
			return err
		}
	}
	return nil
}

func buildpack(name, version string) string {
	return fmt.Sprintf("[[order.group]]\nid = \"paketo-buildpacks/%s\"\nversion = \"%s\"\n", name, version)
}

func staticSite(source *os.Root, rootDir string) (bool, error) {
	for _, name := range languageFiles {
		if _, err := source.Lstat(path.Join(rootDir, name)); !errors.Is(err, fs.ErrNotExist) {
			return false, err
		}
	}
	st, err := source.Lstat(path.Join(rootDir, "public/index.html"))
	return err == nil && st.Mode().IsRegular(), nil
}

// prepareOutput hands the exported image to the push container, which has another user and the registry
// credential. Repository code could write anywhere in this volume, but none of it runs any more: check
// the whole physical tree before the first mode change, hard links too, as chmod would reach their alias.
func prepareOutput(out string, limit int) error {
	root, err := os.OpenRoot(out)
	if err != nil {
		return err
	}
	defer root.Close()
	const image = "layout.invalid/app/result"
	for _, dir := range []string{"layout.invalid", "layout.invalid/app", image} {
		if st, err := root.Lstat(dir); err != nil || !st.IsDir() {
			return errOutput
		}
	}
	tree := []string{"."}
	for i := 0; i < len(tree); i++ {
		name := path.Join(image, tree[i])
		st, err := root.Lstat(name)
		if err != nil {
			return err
		}
		if st.Mode().IsRegular() {
			if sys, ok := st.Sys().(*syscall.Stat_t); !ok || sys.Nlink != 1 {
				return errOutput
			}
			continue
		}
		if !st.IsDir() {
			return errOutput
		}
		dir, err := root.Open(name)
		if err != nil {
			return err
		}
		names, err := dir.Readdirnames(limit + 1 - len(tree))
		dir.Close()
		if err != nil && err != io.EOF || len(tree)+len(names) > limit {
			return errOutput
		}
		for _, n := range names {
			tree = append(tree, path.Join(tree[i], n))
		}
	}
	if err := checkImage(root, image); err != nil {
		return err
	}
	// Move first: a directory without write permission cannot change its parent. Rename refuses an existing directory.
	if err := root.Rename(image, "image"); err != nil {
		return err
	}
	for _, name := range tree {
		name = path.Join("image", name)
		st, err := root.Lstat(name)
		if err != nil {
			return err
		}
		mode := fs.FileMode(0444)
		if st.IsDir() {
			mode = 0555
		}
		if err := root.Chmod(name, mode); err != nil {
			return err
		}
	}
	return nil
}

// checkImage allows one image, and no blob of it that a registry or node would read from a URL instead of
// the layout: crane pushes the manifest as it is, with its URLs. It checks the rest of the image itself.
func checkImage(root *os.Root, image string) error {
	type blob struct {
		MediaType string   `json:"mediaType"`
		Digest    string   `json:"digest"`
		URLs      []string `json:"urls"`
	}
	var index struct {
		Manifests []blob `json:"manifests"`
	}
	if err := readOutput(root, image+"/index.json", &index); err != nil {
		return err
	}
	if len(index.Manifests) != 1 || !digestRE.MatchString(index.Manifests[0].Digest) {
		return errOutput
	}
	switch index.Manifests[0].MediaType {
	case "application/vnd.oci.image.manifest.v1+json", "application/vnd.docker.distribution.manifest.v2+json":
	default:
		return errOutput
	}
	var manifest struct {
		Config blob   `json:"config"`
		Layers []blob `json:"layers"`
	}
	if err := readOutput(root, image+"/blobs/sha256/"+strings.TrimPrefix(index.Manifests[0].Digest, "sha256:"), &manifest); err != nil {
		return err
	}
	for _, b := range append(manifest.Layers, manifest.Config, index.Manifests[0]) {
		if len(b.URLs) != 0 {
			return errOutput
		}
	}
	return nil
}

func readOutput(root *os.Root, name string, into any) error {
	f, err := root.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxOutputJSON+1))
	if err != nil || len(data) > maxOutputJSON || json.Unmarshal(data, into) != nil {
		return errOutput
	}
	return nil
}
