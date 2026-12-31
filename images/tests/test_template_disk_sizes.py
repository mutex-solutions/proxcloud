"""Template virtual disk sizes (owner decision 2026-11-14): 5 GiB native OS, 8 GiB Kubernetes node, and the 20 GiB
of templates built before that stays accepted. The builders, the sanitizer, its in-capsule stream gate and the copy
policy must stay self-contained, so each repeats its numbers; this test keeps them equal. It also pins the checks
that stop a build whose disk filled up, because the new sizes leave much less room."""
import ast
import importlib.util
from pathlib import Path
import re
import subprocess
import sys
import tempfile
import unittest

IMAGES = Path(__file__).resolve().parents[1]


def load(name, file):
    spec = importlib.util.spec_from_file_location(name, IMAGES / file)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


sys.path.insert(0, str(IMAGES))
try:
    import k8s_copy_policy
    import vm_artifact
    import vm_sanitize
    from vm_export import stream_sanitized
finally:
    sys.path.pop(0)
build = load("disk_sizes_build", "build.py")
k8s_config = load("disk_sizes_k8s_config", "k8s-build-config.py")
LEGACY = 20 << 30


class TemplateDiskSizeTests(unittest.TestCase):
    def test_one_size_per_variant_plus_the_legacy_20_gib(self):
        self.assertEqual(vm_sanitize.VIRTUAL_BYTES, {"os": (5 << 30, 6 << 30, LEGACY), "kubernetes": (8 << 30, LEGACY)})
        self.assertEqual(build.DEFAULT_BUILD_DISK_GIB << 30, vm_sanitize.VIRTUAL_BYTES["os"][0])
        # A per-OS build size the sanitizer does not accept would build templates that can never be exported. Of the
        # slugs with no export at all, the desktop ones use the legacy size; the ISO-installed one and those with the
        # NVIDIA driver have a size of their own.
        self.assertEqual({build.build_disk_gib(o) << 30 for o in vm_sanitize.OS} | {LEGACY},
                         set(vm_sanitize.VIRTUAL_BYTES["os"]))
        self.assertTrue(set(vm_sanitize.OS) <= set(build.IMAGES))
        self.assertEqual({o: build.build_disk_gib(o) for o in build.IMAGES
                          if build.build_disk_gib(o) << 30 not in vm_sanitize.VIRTUAL_BYTES["os"]},
                         {"omarchy": 40, "ubuntu-2404-nvidia": 10, "ubuntu-2604-nvidia": 10})
        self.assertFalse({"omarchy", "ubuntu-2404-nvidia", "ubuntu-2604-nvidia"} & set(vm_sanitize.OS))
        self.assertTrue(set(build.BUILD_DISK_GIB_BY_OS) <= set(build.IMAGES))
        self.assertEqual(k8s_config.K8S_BUILD_DISK_GIB << 30, vm_sanitize.VIRTUAL_BYTES["kubernetes"][0])
        self.assertEqual(k8s_copy_policy.VIRTUAL_BYTES, vm_sanitize.VIRTUAL_BYTES["kubernetes"])
        self.assertEqual(stream_sanitized.VIRTUAL_BYTES, vm_sanitize.VIRTUAL_BYTES)

    def test_a_template_keeps_no_seed_and_no_logins_of_its_build(self):
        """Both cleanups remove what systemd and the build's SSH sessions left. The seed's unit writes a new seed when it
        stops, so it stops before the removal and not at the power-off."""
        for script in ("packer/scripts/cleanup.sh", "k8s-node-cleanup.sh"):
            with self.subTest(script), tempfile.TemporaryDirectory() as root:
                text = (IMAGES / script).read_text()
                block = re.search(r"^systemctl stop systemd-random-seed.*\n(rm -f .*)$", text, re.M)
                state = Path(root) / "var/lib"
                for file in ("systemd/random-seed", "systemd/credential.secret", "lastlog/lastlog2.db", "wtmpdb/wtmp.db"):
                    (state / file).parent.mkdir(parents=True, exist_ok=True)
                    (state / file).write_text("of the build")
                fake = 'systemctl() { [ "$*" = "stop systemd-random-seed.service" ] && echo new >"%s/systemd/random-seed"; }\n' % state
                subprocess.run(["sh", "-euc", fake + block[0].replace("/var/lib", str(state))], check=True)
                self.assertEqual([p for p in state.rglob("*") if p.is_file()], [])
                self.assertEqual({p.name for p in state.iterdir()}, {"systemd", "lastlog", "wtmpdb"})

    def test_no_consumer_uses_the_sizes_as_one_number(self):
        """VIRTUAL_BYTES was one int until 2026-11. Code written against that still imports and merges cleanly, then
        refuses every template (`size == VIRTUAL_BYTES`) or raises (`size <= VIRTUAL_BYTES`). Outside the copy
        policy, whose own VIRTUAL_BYTES is the Kubernetes row, every use must pick a variant row."""
        for path in sorted(IMAGES.rglob("*.py")):
            if "tests" in path.parts or path.name == "k8s_copy_policy.py":
                continue
            tree = ast.parse(path.read_text())
            rows = {id(n.value) for n in ast.walk(tree) if isinstance(n, ast.Subscript)}
            rows |= {id(t) for n in ast.walk(tree) if isinstance(n, ast.Assign) for t in n.targets}
            for n in ast.walk(tree):
                if getattr(n, "id", getattr(n, "attr", "")) == "VIRTUAL_BYTES":
                    self.assertTrue(id(n) in rows, "%s:%d uses VIRTUAL_BYTES without a variant row"
                                    % (path.relative_to(IMAGES), n.lineno))

    def test_every_accepted_size_fits_the_artifact_contract_and_is_whole_gib(self):
        for sizes in vm_sanitize.VIRTUAL_BYTES.values():
            for size in sizes:
                self.assertTrue(vm_artifact.MIN_VIRTUAL_BYTES <= size <= vm_artifact.MAX_VIRTUAL_BYTES)
                self.assertEqual(size % (1 << 30), 0)  # The cold boot reads the import back as size=<n>G.
        self.assertEqual(vm_artifact.MIN_VIRTUAL_BYTES, min(min(s) for s in vm_sanitize.VIRTUAL_BYTES.values()))

    def test_portal_contract_has_the_same_bounds(self):
        go = (IMAGES.parent / "internal/templateupdates/vmartifact.go").read_text()
        bounds = {name: int(n) << 30 for name, n in re.findall(r"(M(?:in|ax)VirtualSizeBytes) += ([0-9]+) << 30", go)}
        self.assertEqual(bounds, {"MinVirtualSizeBytes": vm_artifact.MIN_VIRTUAL_BYTES,
                                  "MaxVirtualSizeBytes": vm_artifact.MAX_VIRTUAL_BYTES})

    def test_a_full_disk_stops_the_native_build(self):
        """Every provisioning command runs under `sh -eu`, the package manager is never allowed to fail, and a
        nearly full root filesystem is refused before the clone can become a template."""
        template = (IMAGES / "packer/template.pkr.hcl").read_text()
        self.assertIn('execute_command = "sudo -n sh -eu {{ .Path }}"', template)
        self.assertIn('scripts         = var.scripts', template)
        self.assertRegex(template, r'variable "scripts" \{\n  type    = list\(string\)\n'
                                   r'  default = \["scripts/base\.sh", "scripts/cleanup\.sh"\]\n\}')
        scripts = {path.name: path.read_text() for path in (IMAGES / "packer/scripts").glob("*.sh")}
        for name, script in scripts.items():
            for line in script.splitlines():
                if line.strip().startswith(("apt-get", "pacman")):
                    self.assertNotRegex(line, r"\|\||;|&&|2>", name)
        base = scripts["base.sh"]
        self.assertRegex(base, r"(?m)^df -Pk /\napt-get update -qq\n.*dist-upgrade\n.*\ndf -Pk /$")
        arch = scripts["base-arch.sh"]
        self.assertRegex(arch, r"(?m)^df -Pk /\npacman -Syu --noconfirm\npacman -S .*\ndf -Pk /$")
        # `cipassword` alone must log in: the build stops when password SSH is still off, whatever turned it off.
        self.assertRegex(arch, r"(?m)^sshd -T \| grep -qix 'passwordauthentication yes'$")
        # Omarchy: a full upgrade to the channel the installer names (it leaves no package database, and a sync
        # alone would be a partial upgrade) past Omarchy's own guard, then the three contract packages; nothing
        # else from pacman, and the same password-login gate.
        omarchy = scripts["base-omarchy.sh"]
        self.assertRegex(omarchy, r"(?m)^df -Pk /\nOMARCHY_ALLOW_DIRECT_PACMAN=1 pacman -Syu --noconfirm\n"
                                  r"pacman -S --noconfirm --needed qemu-guest-agent cloud-init cloud-guest-utils\ndf -Pk /$")
        self.assertEqual(re.findall(r"(?m)^(?:\S+=\S+ )*pacman -S\S*", omarchy),
                         ["OMARCHY_ALLOW_DIRECT_PACMAN=1 pacman -Syu", "pacman -S"])
        self.assertNotRegex(omarchy, r"(?m)^\S+=\S+ pacman .*(\|\||;|&&|2>)")
        self.assertRegex(omarchy, r"(?m)^sshd -T \| grep -qix 'passwordauthentication yes'$")
        cleanup = scripts["cleanup.sh"]
        self.assertRegex(cleanup, r"(?m)^if command -v apt-get >/dev/null; then\n  apt-get -y -qq autoremove --purge\n"
                                  r"  apt-get clean\n  rm -rf /var/lib/apt/lists/\*\nelse\n(?:  #.*\n)*"
                                  r"  rm -rf /var/cache/pacman/pkg/\* /etc/pacman\.d/gnupg\nfi\nrm -rf /tmp/\* /var/tmp/\*$")
        # pacman's own "clean all" removes nothing under --noconfirm (the question defaults to No).
        self.assertNotIn("pacman -S", cleanup)
        # A key made in the build VM (SSH host keys, the ssl-cert package's self-signed key) never reaches a template.
        self.assertRegex(cleanup, r"(?m)^rm -f /etc/ssh/ssh_host_\*\n(?:#.*\n)*"
                                  r"rm -f /etc/ssl/private/ssl-cert-snakeoil\.key /etc/ssl/certs/ssl-cert-snakeoil\.pem\n"
                                  r"find /etc/ssl/certs -lname ssl-cert-snakeoil\.pem -delete$")
        self.assert_free_space_guard(cleanup, before="fstrim")

    def test_a_nearly_full_kubernetes_node_image_is_refused(self):
        cleanup = (IMAGES / "k8s-build-cleanup.sh").read_text()
        self.assertIn("set -euo pipefail", cleanup)
        self.assert_free_space_guard(cleanup, before="sync")

    def assert_free_space_guard(self, script, before):
        guard = ('MIN_FREE_KIB=1048576\n(?:df -Pk /\n)?set -- \\$\\(df -Pk / \\| tail -n 1\\)\n'
                 '\\[ "\\$4" -ge "\\$MIN_FREE_KIB" \\] \\|\\| \\{ echo "[^"\n]*" >&2; exit 1; \\}\n' + before)
        self.assertRegex(script, guard)


if __name__ == "__main__":
    unittest.main()
