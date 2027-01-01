package main

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

func write(t *testing.T, base string, files map[string]string) {
	t.Helper()
	for name, text := range files {
		name = filepath.Join(base, name)
		if err := os.MkdirAll(filepath.Dir(name), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
}

func platform(t *testing.T, rootDir string, files ...string) map[string]string {
	t.Helper()
	base := t.TempDir()
	source := map[string]string{"workspace/source/README": "", "platform/.volume": "", "scratch/.volume": "", "out/.volume": ""}
	for _, name := range files {
		source["workspace/source/"+name] = `id = "repository/choice"`
	}
	write(t, base, source)
	if err := writePlatform(base, rootDir); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"scratch/layers", "scratch/home", "scratch/tmp", "out/layout.invalid/run"} {
		if st, err := os.Stat(filepath.Join(base, dir)); err != nil || !st.IsDir() || st.Mode().Perm() != 0755 {
			t.Fatal(dir, st, err)
		}
	}
	got := map[string]string{}
	for _, name := range []string{"run.toml", "order.toml", "env/BP_WEB_SERVER"} {
		data, err := os.ReadFile(filepath.Join(base, "platform", name))
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		got[name] = string(data)
	}
	if got["run.toml"] != "[[images]]\nimage = \"layout.invalid/run:base\"\n" {
		t.Fatal(got["run.toml"])
	}
	if writePlatform(base, rootDir) == nil {
		t.Fatal("accepted used volumes")
	}
	return got
}

func TestPlatformOrder(t *testing.T) {
	const procfile = "[[order.group]]\nid = \"paketo-buildpacks/procfile\"\nversion = \"5.15.10\"\noptional = true\n"
	group := func(name, version string) string {
		return "[[order]]\n[[order.group]]\nid = \"paketo-buildpacks/" + name + "\"\nversion = \"" + version + "\"\n"
	}
	languages := group("go", "4.25.1") + procfile + group("python", "2.74.0") + procfile + group("java", "25.1.0") + procfile + group("nodejs", "11.2.1") + procfile
	for _, files := range [][]string{
		nil,
		{"project.toml", "Dockerfile", "order.toml", "platform/env/BP_WEB_SERVER", "package.json"},
		{"public/index.html", "package.json"}, {"public/index.html", "go.mod"}, {"public/index.html", "Pipfile"},
		{"public/index.html", "pyproject.toml"}, {"public/index.html", "requirements.txt"}, {"public/index.html", "pom.xml"},
		{"public/index.html", "build.gradle.kts"}, {"public/index.html/file"}, {"other/public/index.html"},
	} {
		if got := platform(t, "", files...); got["order.toml"] != languages || got["env/BP_WEB_SERVER"] != "" {
			t.Fatal(files, got)
		}
	}
	for rootDir, files := range map[string][]string{"": {"public/index.html", "project.toml", "Dockerfile"}, "site": {"package.json", "site/public/index.html"}} {
		if got := platform(t, rootDir, files...); got["order.toml"] != group("web-servers", "5.1.0") || got["env/BP_WEB_SERVER"] != "nginx" {
			t.Fatal(rootDir, got)
		}
	}
}

// The apps of the release check (docs/function-build-qualification.md) must be built by the order they stand for.
func TestReleaseRecipes(t *testing.T) {
	dir := "../../test/fixtures/function-buildpacks"
	for name, files := range map[string][]string{
		"node": {"package.json", "package-lock.json", "server.js"}, "python": {"requirements.txt", "Procfile", "app.py"},
		"go": {"go.mod", "main.go"}, "java": {"pom.xml", "src/main/java/Main.java"}, "static": {"public/index.html"},
	} {
		var got []string
		answer := false
		if err := fs.WalkDir(os.DirFS(filepath.Join(dir, name)), ".", func(file string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			data, err := os.ReadFile(filepath.Join(dir, name, file))
			got = append(got, file)
			answer = answer || strings.Contains(string(data), "buildpacks-"+name+" v1")
			return err
		}); err != nil {
			t.Fatal(err)
		}
		slices.Sort(got)
		slices.Sort(files)
		if !slices.Equal(got, files) || !answer {
			t.Fatal(name, got, answer)
		}
		if order := platform(t, "", files...)["order.toml"]; strings.Contains(order, "web-servers") != (name == "static") {
			t.Fatal(name, order)
		}
	}
}

const layout = "layout.invalid/app/result/"

var (
	blobs      = layout + "blobs/sha256/"
	manifestID = strings.Repeat("a", 64)
	configID   = strings.Repeat("c", 64)
	layerID    = strings.Repeat("d", 64)
)

// manifest describes the same local image each time; config and layer add fields to those descriptors.
func manifest(config, layer string) string {
	return `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json",` +
		`"config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":"sha256:` + configID + `","size":2` + config + `},` +
		`"layers":[{"mediaType":"application/vnd.oci.image.layer.v1.tar+gzip","digest":"sha256:` + layerID + `","size":5` + layer + `}]}`
}

func exported(t *testing.T) string {
	t.Helper()
	out := t.TempDir()
	write(t, out, map[string]string{
		layout + "oci-layout":        `{"imageLayoutVersion":"1.0.0"}`,
		layout + "index.json":        `{"schemaVersion":2,"manifests":[{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"sha256:` + manifestID + `","size":2}]}`,
		blobs + manifestID:           manifest("", ""),
		blobs + configID:             "{}",
		blobs + layerID:              "layer",
		"layout.invalid/run/.volume": "",
	})
	return out
}

func TestPrepareOutput(t *testing.T) {
	out := exported(t)
	if err := prepareOutput(out, 12); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]fs.FileMode{"": 0555, "index.json": 0444, "blobs": 0555, "blobs/sha256": 0555, "blobs/sha256/" + manifestID: 0444} {
		st, err := os.Lstat(filepath.Join(out, "image", name))
		if err != nil || st.Mode().Perm() != want {
			t.Fatal(name, st, err)
		}
	}
	if err := filepath.WalkDir(filepath.Join(out, "image"), func(p string, d fs.DirEntry, err error) error {
		if d.IsDir() {
			return os.Chmod(p, 0755) // let the test remove it
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func TestPrepareOutputRefuses(t *testing.T) {
	image := `{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"sha256:` + manifestID + `"}`
	index := func(text string) func(string) error {
		return func(out string) error {
			return os.WriteFile(filepath.Join(out, layout, "index.json"), []byte(text), 0600)
		}
	}
	blob := func(text string) func(string) error {
		return func(out string) error { return os.WriteFile(filepath.Join(out, blobs+manifestID), []byte(text), 0600) }
	}
	const urls = `,"urls":["https://example.org/blob"]`
	parent := func(name string) func(string) error {
		return func(out string) error {
			name := filepath.Join(out, name)
			if err := os.Rename(name, name+".real"); err != nil {
				return err
			}
			return os.Symlink(filepath.Base(name)+".real", name)
		}
	}
	for name, change := range map[string]func(out string) error{
		"linked host":        parent("layout.invalid"),
		"linked app":         parent("layout.invalid/app"),
		"linked result":      parent("layout.invalid/app/result"),
		"no image":           func(out string) error { return os.RemoveAll(filepath.Join(out, layout)) },
		"no index":           func(out string) error { return os.Remove(filepath.Join(out, layout, "index.json")) },
		"symlink":            func(out string) error { return os.Symlink(configID, filepath.Join(out, blobs+"link")) },
		"fifo":               func(out string) error { return syscall.Mkfifo(filepath.Join(out, layout, "pipe"), 0600) },
		"existing target":    func(out string) error { return os.Mkdir(filepath.Join(out, "image"), 0755) },
		"two images":         index(`{"manifests":[` + image + `,` + image + `]}`),
		"empty index":        index(`{"manifests":[]}`),
		"nested index":       index(`{"manifests":[` + strings.Replace(image, "manifest.v1", "index.v1", 1) + `]}`),
		"external blob":      index(`{"manifests":[` + strings.TrimSuffix(image, "}") + urls + `}]}`),
		"oversized index":    index(`{"manifests":[` + image + `]}` + strings.Repeat(" ", maxOutputJSON)),
		"not an index":       index(`no`),
		"external config":    blob(manifest(urls, "")),
		"external layer":     blob(manifest("", urls)),
		"oversized manifest": blob(manifest("", "") + strings.Repeat(" ", maxOutputJSON)),
		"not a manifest":     blob(`no`),
		"no manifest":        func(out string) error { return os.Remove(filepath.Join(out, blobs+manifestID)) },
		"no digest":          index(`{"manifests":[{"mediaType":"application/vnd.oci.image.manifest.v1+json"}]}`),
		"digest path":        index(strings.Replace(`{"manifests":[`+image+`]}`, manifestID, "../sha256/"+manifestID, 1)),
		"hard link inside": func(out string) error {
			return os.Link(filepath.Join(out, layout, "oci-layout"), filepath.Join(out, layout, "copy"))
		},
		"hard link outside": func(out string) error {
			return os.Link(filepath.Join(out, layout, "oci-layout"), filepath.Join(out, "alias"))
		},
		"too many entries": func(out string) error {
			for _, name := range []string{"a", "b", "c", "d", "e"} {
				if err := os.Mkdir(filepath.Join(out, layout, "blobs", name), 0755); err != nil {
					return err
				}
			}
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			out := exported(t)
			if err := change(out); err != nil {
				t.Fatal(err)
			}
			if prepareOutput(out, 12) == nil {
				t.Fatal("accepted")
			}
			if st, err := os.Lstat(filepath.Join(out, "image/index.json")); err == nil {
				t.Fatal("moved", st)
			}
			// No mode may change before the whole tree is accepted.
			for _, name := range []string{blobs + manifestID, layout + "oci-layout", "alias"} {
				if st, err := os.Stat(filepath.Join(out, name)); err == nil && st.Mode().Perm() != 0600 {
					t.Fatal("changed", name, st.Mode())
				}
			}
		})
	}
}
