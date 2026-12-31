package dbaas

import (
	"slices"
	"strings"

	"github.com/distribution/reference"
	"golang.org/x/mod/semver"
)

// PostgresRuntimeOption is a location's pin for PostgreSQL 18 standard-trixie on amd64.
// Only the SQL version is public. An empty image means the library ships in the base image.
type PostgresRuntimeOption struct {
	SQLVersion string
	Image      string
}

// ResolvePostgresRuntime reads the operator's database block after catalog and placement decoding.
// A missing or incompatible option takes only that offer off sale, not the database service.
func (c Config) ResolvePostgresRuntime(db map[string]any) map[string]PostgresRuntimeOption {
	runtime, _ := dig(db, "engines", EnginePostgreSQL, "runtime").(map[string]any)
	offer := c.Engines[EnginePostgreSQL]
	if runtime["profile"] != "pg18-standard-trixie-amd64" || offer.Closed || !slices.Contains(offer.Versions, "18") ||
		exactChart(c.ChartVersion) == "" || !chartAtLeast(c.ChartVersion, []int{0, 8, 0}) {
		return nil
	}
	for _, selector := range []map[string]string{c.NodeSelector, c.NamespacePlacement.NodeSelector} {
		arch, os := selector["kubernetes.io/arch"], selector["kubernetes.io/os"]
		if (arch != "" && arch != "amd64") || (os != "" && os != "linux") {
			return nil
		}
	}
	options := map[string]PostgresRuntimeOption{}
	if runtime["pgaudit"] == true {
		options["pgaudit"] = PostgresRuntimeOption{SQLVersion: "18.1"}
	}
	volume, _ := runtime["imageVolume"].(map[string]any)
	if !supportsImageVolume(volume) {
		return options
	}
	for name, version := range map[string]string{"postgis": "3.7.1", "pg_cron": "1.6"} {
		image := digStr(runtime, name, "image")
		ref, err := reference.ParseNamed(image)
		pin, pinned := ref.(reference.Digested)
		if err == nil && pinned && pin.Digest().Algorithm() == "sha256" && digStr(runtime, name, "sqlVersion") == version {
			options[name] = PostgresRuntimeOption{SQLVersion: version, Image: image}
		}
	}
	return options
}

// The operator supplies the lowest Kubernetes and node runtime versions in the tested pool.
// ImageVolume is on by default from 1.35, but a site may still disable it.
func supportsImageVolume(volume map[string]any) bool {
	kube := "v" + strings.TrimPrefix(digStr(volume, "kubernetesVersion"), "v")
	gate, set := volume["featureGate"]
	if !set {
		gate = semver.Compare(kube, "v1.35.0") >= 0
	}
	if gate != true || semver.Major(kube) != "v1" || semver.Compare(kube, "v1.33.0") < 0 {
		return false
	}
	name, version, _ := strings.Cut(digStr(volume, "containerRuntime"), "://")
	v := "v" + strings.TrimPrefix(version, "v")
	return name == "containerd" && semver.Compare(v, "v2.1.0") >= 0 ||
		name == "cri-o" && semver.Compare(v, "v1.31.0") >= 0
}
