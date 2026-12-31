package images

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json/v2"
	"regexp"
	"time"
)

// Reviewed release commitments are included in the binary. A new build input set invalidates
// an older output even when an operator supplies its exact old OCI digest.
// Nothing in the network, a PVE tag or a project request can add to it. Release reviewers
// own the three versioned files; an operator approves an image for the own site only, in
// PROXCLOUD_GITHUB_RUNNER_APPROVALS_FILE.
//
//go:embed runner-release/inputs-v1.json
var runnerInputs []byte

//go:embed runner-release/published-v1.json
var runnerPublished []byte

// The private builder policy stays offline. Only its review commitment goes in this repository.
//
//go:embed runner-release/builder-v1.json
var runnerBuilder []byte

type releaseDoc[T any] struct {
	Schema   int    `json:"schema"`
	Slug     string `json:"slug"`
	Reviewed *T     `json:"reviewed"`
}
type runnerBuildInputs struct {
	Runner    string   `json:"runner"`
	RunnerSHA string   `json:"runner_sha256"`
	Go        string   `json:"go"`
	GoSHA     string   `json:"go_sha256"`
	UbuntuSHA string   `json:"ubuntu_sha256"`
	Images    []string `json:"images"`
}
type runnerPublishedOutput struct {
	Package      string `json:"package"`
	OCI          string `json:"oci_digest"`
	Disk         string `json:"disk_sha256"`
	Manifest     string `json:"manifest_sha256"`
	Inputs       string `json:"inputs_sha256"`
	Evidence     string `json:"qualification_sha256"`
	SourceCommit string `json:"source_commit"`
	Build        string `json:"build_version"`
	Run          string `json:"export_run"`
	Provenance   string `json:"provenance_sha256"`
	Builder      string `json:"builder_sha256"`
}

const privateRunnerPackage = "ghcr.io/mutex-solutions/proxcloud-vm-ubuntu-2404-runner"

var runnerHex = regexp.MustCompile(`^[0-9a-f]{64}$`)
var runnerSemver = regexp.MustCompile(`^[1-9][0-9]*\.[0-9]+\.[0-9]+$`)
var runnerImageRef = regexp.MustCompile(`^docker\.io/[a-z0-9_-]+/[a-z0-9_-]+@sha256:[0-9a-f]{64}$`)
var runnerBuildStamp = regexp.MustCompile(`^[0-9]{14}$`)
var runnerSource = regexp.MustCompile(`^[0-9a-f]{40}$`)
var runnerExportRun = regexp.MustCompile(`^https://github\.com/mutex-solutions/proxcloud/actions/runs/[1-9][0-9]{0,19}$`)

func approvedRunnerDigest(inputs, output, builder []byte) string {
	var ins releaseDoc[runnerBuildInputs]
	var pub releaseDoc[runnerPublishedOutput]
	if len(inputs) > 16384 || len(output) > 8192 || json.Unmarshal(inputs, &ins, json.RejectUnknownMembers(true)) != nil || json.Unmarshal(output, &pub, json.RejectUnknownMembers(true)) != nil || ins.Schema != 1 || pub.Schema != 1 || ins.Slug != "ubuntu-2404-runner" || pub.Slug != ins.Slug || ins.Reviewed == nil || pub.Reviewed == nil {
		return ""
	}
	i, o := ins.Reviewed, pub.Reviewed
	sum := sha256.Sum256(inputs)
	if !runnerSemver.MatchString(i.Runner) || !runnerSemver.MatchString(i.Go) || !runnerHex.MatchString(i.UbuntuSHA) || !runnerHex.MatchString(i.RunnerSHA) || !runnerHex.MatchString(i.GoSHA) || len(i.Images) == 0 || len(i.Images) > 16 {
		return ""
	}
	seen := map[string]bool{}
	for _, ref := range i.Images {
		if seen[ref] || !runnerImageRef.MatchString(ref) {
			return ""
		}
		seen[ref] = true
	}
	if o.Package != privateRunnerPackage || len(o.OCI) != 71 || o.OCI[:7] != "sha256:" || !runnerHex.MatchString(o.OCI[7:]) || o.Inputs != hex.EncodeToString(sum[:]) || !runnerHex.MatchString(o.Disk) || !runnerHex.MatchString(o.Manifest) || !runnerHex.MatchString(o.Evidence) || !runnerHex.MatchString(o.Provenance) || !runnerBuildStamp.MatchString(o.Build) || !runnerSource.MatchString(o.SourceCommit) || !runnerExportRun.MatchString(o.Run) {
		return ""
	}
	if _, err := time.Parse("20060102150405", o.Build); err != nil {
		return ""
	}
	var policy releaseDoc[string]
	if len(builder) > 8192 || json.Unmarshal(builder, &policy, json.RejectUnknownMembers(true)) != nil || policy.Schema != 1 || policy.Slug != ins.Slug || policy.Reviewed == nil || !runnerHex.MatchString(*policy.Reviewed) || *policy.Reviewed != o.Builder {
		return ""
	}
	return o.OCI
}

var reviewedRunnerDigest = approvedRunnerDigest(runnerInputs, runnerPublished, runnerBuilder)

// ReviewedRunnerArtifact checks the full OCI artifact identity, not a template
// tag, disk digest, or shortened digest. It grants no site or project authority.
func ReviewedRunnerArtifact(digest string) bool {
	return digest != "" && digest == reviewedRunnerDigest
}
func ReviewedRunnerArtifactDigest() string { return reviewedRunnerDigest }
