package images

import (
	"os"
	"regexp"
	"testing"
)

// The portal runs what Packer runs, script by script as the variable files of the driver images name them: one that they get
// and the portal does not know would make two different images of one name.
func TestEmbeddedScriptsArePackers(t *testing.T) {
	embedded := map[string]string{"scripts/nvidia.sh": Nvidia, "scripts/nvidia-server.sh": NvidiaServer, "scripts/cleanup.sh": Cleanup}
	for path, text := range embedded {
		if file, err := os.ReadFile("packer/" + path); err != nil || string(file) != text || text == "" {
			t.Errorf("%s is not the file that Packer runs (%v)", path, err)
		}
	}
	if file, err := os.ReadFile("k8s-node-cleanup.sh"); err != nil || string(file) != NodeCleanup {
		t.Errorf("k8s-node-cleanup.sh: %v", err)
	}
	for _, slug := range []string{"ubuntu-2404-nvidia", "ubuntu-2604-nvidia"} {
		vars, err := os.ReadFile("packer/os/" + slug + ".pkrvars.hcl")
		if err != nil {
			t.Fatal(err)
		}
		var known int
		for _, m := range regexp.MustCompile(`"(scripts/[^"]+)"`).FindAllStringSubmatch(string(vars), -1) {
			if _, ok := embedded[m[1]]; ok {
				known++
			} else if m[1] != "scripts/base.sh" { // the plain image has it already
				t.Errorf("%s runs %s, which the portal does not", slug, m[1])
			}
		}
		if known != len(embedded) {
			t.Errorf("%s runs %d of the %d scripts of the portal", slug, known, len(embedded))
		}
	}
}
