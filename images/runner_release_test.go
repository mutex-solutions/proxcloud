package images

import (
	"crypto/sha256"
	"fmt"
	"strings"
	"testing"
)

func TestReviewedRunnerRelease(t *testing.T) {
	if ReviewedRunnerArtifactDigest() != "" || ReviewedRunnerArtifact("") || ReviewedRunnerArtifact("sha256:"+strings.Repeat("0", 64)) {
		t.Fatal("unreviewed release enabled")
	}
	input := []byte(fmt.Sprintf(`{"schema":1,"slug":"ubuntu-2404-runner","reviewed":{"go":"1.2.3","runner":"2.3.4","go_sha256":%q,"runner_sha256":%q,"ubuntu_sha256":%q,"images":[%q]}}`, strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64), "docker.io/library/test@sha256:"+strings.Repeat("d", 64)))
	oci, ev, prov := []byte("inert OCI fixture"), []byte("inert checked qualification fixture"), []byte("inert verified-result fixture")
	d := fmt.Sprintf("sha256:%x", sha256.Sum256(oci))
	out := fmt.Sprintf(`{"schema":1,"slug":"ubuntu-2404-runner","reviewed":{"package":%q,"oci_digest":%q,"disk_sha256":%q,"manifest_sha256":%q,"qualification_sha256":"%x","provenance_sha256":"%x","inputs_sha256":"%x","source_commit":%q,"build_version":"20261224000000","export_run":"https://github.com/mutex-solutions/proxcloud/actions/runs/1"}}`, privateRunnerPackage, d, strings.Repeat("a", 64), strings.Repeat("b", 64), sha256.Sum256(ev), sha256.Sum256(prov), sha256.Sum256(input), strings.Repeat("a", 40))
	policy := strings.Repeat("e", 64)
	builder := []byte(fmt.Sprintf(`{"schema":1,"slug":"ubuntu-2404-runner","reviewed":%q}`, policy))
	out = strings.Replace(out, `"package":`, fmt.Sprintf(`"builder_sha256":%q,"package":`, policy), 1)
	if approvedRunnerDigest(input, []byte(out), builder) != d {
		t.Fatal("matching reviewed byte identities refused")
	}
	for _, bad := range []string{strings.Replace(out, privateRunnerPackage, "foreign", 1), strings.Replace(out, `"schema":1`, `"schema":1,"schema":1`, 1), strings.Replace(out, `"schema":1`, `"schema":1,"url":"override"`, 1), strings.Replace(out, "20261224000000", "20261324000000", 1), strings.Replace(out, policy, strings.Repeat("f", 64), 1)} {
		if approvedRunnerDigest(input, []byte(bad), builder) != "" {
			t.Fatal("bad output accepted")
		}
	}
	if approvedRunnerDigest(append(input, ' '), []byte(out), builder) != "" || approvedRunnerDigest(input, []byte(out), runnerBuilder) != "" {
		t.Fatal("changed input/unreviewed builder accepted")
	}
}
