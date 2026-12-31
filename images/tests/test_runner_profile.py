"""Only render recipes and inspect the image contract; never build/boot/download."""
import argparse
import contextlib
import io
import pathlib
import subprocess
import tempfile
import unittest
from unittest.mock import Mock, patch

from images import build, runner_profile as runner, vm_sanitize


class RunnerImageTest(unittest.TestCase):
    def setUp(self):
        self.release = {"runner": "2.3.4", "runner_sha256": "a" * 64, "go": "1.2.3", "go_sha256": "b" * 64,
                        "ubuntu_sha256": "d" * 64, "images": ["docker.io/library/example@sha256:" + "c" * 64]}

    def test_unreviewed_inputs_never_contact_provider(self):
        api = Mock()
        with patch.object(runner, "reviewed_inputs", side_effect=ValueError("not reviewed")), self.assertRaisesRegex(ValueError, "not reviewed"):
            build.cmd_build(api, argparse.Namespace(os=runner.SLUG), build.UBUNTU_2404)
        self.assertEqual(api.mock_calls, [])
        self.assertNotIn(runner.SLUG, build.IMAGES)
        self.assertNotIn(runner.SLUG, vm_sanitize.OS)
        self.assertEqual(vm_sanitize.SANITIZE_OS[runner.SLUG], vm_sanitize.OS["ubuntu-2404"])
        self.assertFalse(vm_sanitize.pacman(runner.SLUG))
        for key, value in [("runner", "latest"), ("runner_sha256", ""), ("go", "2.0;no"), ("images", []), ("images", ["ubuntu:latest"])]:
            with self.subTest(key=key), self.assertRaises(ValueError):
                runner.provisioning(dict(self.release, **{key: value}))

    def test_committed_pins_can_build(self):
        pins = runner.reviewed_inputs()
        self.assertIn("docker pull --platform linux/amd64 '%s'" % pins["images"][0], runner.provisioning(pins))
        # A pinned checksum needs a source that does not move: the dated release, never `current`.
        for key in ("url", "sums"):
            self.assertRegex(build.RUNNER_UBUNTU[key], r"/releases/noble/release-[0-9]{8}/")
        api = Mock(); api.vms.return_value = []
        with patch.object(build, "create_base", side_effect=SystemExit("stop")) as create, self.assertRaises(SystemExit):
            build.cmd_build(api, argparse.Namespace(os=runner.SLUG, node="node", if_missing=False), build.RUNNER_UBUNTU)
        self.assertEqual((create.call_args.args[2]["checksum"], create.call_args.args[2]["url"]), (pins["ubuntu_sha256"], build.RUNNER_UBUNTU["url"]))

    def test_rendered_fixture_and_export_candidate(self):
        script = runner.provisioning(self.release)
        self.assertLess(script.index("sha256sum -c"), script.index("tar --no-same-owner"))
        self.assertIn("/opt/hostedtoolcache/go/1.2.3/x64.complete", script)
        self.assertIn(self.release["images"][0], script)
        def candidate(vmid, stamp, **other):
            return dict({"vmid": vmid, "node": "node", "pool": build.POOL, "template": 1, "name": "pc-ubuntu-2404-runner-" + stamp,
                         "tags": "proxcloud;pc-runner-candidate"}, **other)
        # What a build leaves: never an import of the portal, a template of another node or one that somebody renamed.
        others = [candidate(9101, "202601010000", tags="proxcloud;pc-runner-image;pc-tu-import"), candidate(9102, "202601010000", node="b"),
                  candidate(9103, "202601010000", name="keep-me"), candidate(9104, "202601010000", template=0)]
        api = Mock(); api.vms.return_value = others + [candidate(9303, "202612310000"), candidate(9302, "203001010000"), candidate(9301, "202612240000")]
        def packer(args, base, vmid, name, version):
            api.call.return_value = {"template": 1, "name": name, "digest": "fixture-config",
                                     "tags": f"proxcloud;pc-building;pc-img-{args.os};pc-v-{version}"}
        a = argparse.Namespace(os=runner.SLUG,node="node",if_missing=False,keep=2)
        with patch.object(runner,"reviewed_inputs",return_value=self.release), patch.object(build,"create_base",return_value=9201) as create, \
                patch.object(build,"next_vmid",return_value=9202),patch.object(build,"packer", side_effect=packer), \
                patch.object(build,"smoke_test",side_effect=AssertionError),patch.object(build,"prune_candidates",side_effect=AssertionError),contextlib.redirect_stdout(io.StringIO()):
            build.cmd_build(api,a,build.UBUNTU_2404)
        self.assertEqual(create.call_args.args[2]["checksum"], self.release["ubuntu_sha256"])
        self.assertEqual([c.args for c in api.destroy.call_args_list], [("node", 9201), ("node", 9301)])  # The base, then the oldest.
        self.assertEqual([c.kwargs["tags"] for c in api.call.call_args_list if "tags" in c.kwargs],["proxcloud;pc-runner-candidate"])

    def test_launcher_says_that_it_read_the_canary(self):
        guest = (pathlib.Path(build.HERE)/"packer/scripts/runner.sh").read_text()
        launcher = guest.split("/usr/local/libexec/pc-runner-launch <<'EOF'\n")[1].split("\nEOF\n")[0]
        for job, code, seen in (("pc-smoke-only-v1", 0, True), ("", 1, False), (None, 1, False)):
            with self.subTest(job=job), tempfile.TemporaryDirectory() as d:
                run = pathlib.Path(d)
                (run/"sleep").write_text("#!/bin/sh\n"); (run/"sleep").chmod(0o755)
                if job is not None:
                    (run/"jit").write_text(job)
                done = subprocess.run(["/bin/sh", "-c", launcher.replace("/run/pc-runner", d)], env={"PATH": d+":/usr/bin:/bin"},
                                      capture_output=True, timeout=30)
                self.assertEqual((done.returncode, (run/"canary-read").exists(), (run/"jit").exists()), (code, seen, False))

    def test_boot_and_sanitizer_agree(self):
        guest = (pathlib.Path(build.HERE)/"packer/scripts/runner.sh").read_text()
        self.assertIn(vm_sanitize.RUNNER_CLOUD.decode()+"EOF\n", guest)
        for required in ["/proc/swaps", "pc-runner-life-", "AccuracySec=1s", "--on-boot=", "pc-runner-deadline.timer", "PathChanged=/run/pc-runner/jit", "mkdir spent", "rm -f jit", "--jitconfig", "StandardOutput=null", "BUILDX_CONFIG=", "buildkitd.default.toml"]:
            self.assertIn(required,guest)
        self.assertNotIn("dirty_ratio",guest)
        self.assertIn("/opt/actions-runner/.credentials*",vm_sanitize.native_patterns(runner.SLUG))
        self.assertIn("/etc/cloud/cloud.cfg.d/*",vm_sanitize.native_patterns("ubuntu-2404"))
