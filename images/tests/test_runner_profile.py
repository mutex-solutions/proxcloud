"""Only render recipes and inspect their private image contract; never build/boot/download."""
import argparse
import contextlib
import io
import pathlib
import unittest
from unittest.mock import Mock, patch

from images import build, runner_profile as runner, vm_sanitize


class RunnerImageTest(unittest.TestCase):
    def setUp(self):
        self.release = {"runner": "2.3.4", "runner_sha256": "a" * 64, "go": "1.2.3", "go_sha256": "b" * 64,
                        "ubuntu_sha256": "d" * 64, "images": ["docker.io/library/example@sha256:" + "c" * 64]}

    def test_unreviewed_inputs_never_contact_provider(self):
        api = Mock()
        with self.assertRaisesRegex(ValueError, "not reviewed"):
            build.cmd_build(api, argparse.Namespace(os=runner.SLUG), build.UBUNTU_2404)
        self.assertEqual(api.mock_calls, [])
        self.assertNotIn(runner.SLUG, build.IMAGES)
        self.assertNotIn(runner.SLUG, vm_sanitize.OS)
        self.assertEqual(vm_sanitize.SANITIZE_OS[runner.SLUG], vm_sanitize.OS["ubuntu-2404"])
        self.assertFalse(vm_sanitize.pacman(runner.SLUG))
        for key, value in [("runner", "latest"), ("runner_sha256", ""), ("go", "2.0;no"), ("images", []), ("images", ["ubuntu:latest"])]:
            with self.subTest(key=key), self.assertRaises(ValueError):
                runner.provisioning(dict(self.release, **{key: value}))

    def test_rendered_fixture_and_private_candidate(self):
        script = runner.provisioning(self.release)
        self.assertLess(script.index("sha256sum -c"), script.index("tar --no-same-owner"))
        self.assertIn("/opt/hostedtoolcache/go/1.2.3/x64.complete", script)
        self.assertIn(self.release["images"][0], script)
        api = Mock(); api.vms.return_value = []
        def packer(args, base, vmid, name, version):
            api.call.return_value = {"template": 1, "name": name, "digest": "fixture-config",
                                     "tags": f"proxcloud;pc-building;pc-img-{args.os};pc-v-{version}"}
        a = argparse.Namespace(os=runner.SLUG,node="node",if_missing=False)
        with patch.object(runner,"reviewed_inputs",return_value=self.release), patch.object(build,"create_base",return_value=9201) as create, \
                patch.object(build,"next_vmid",return_value=9202),patch.object(build,"packer", side_effect=packer), \
                patch.object(build,"smoke_test",side_effect=AssertionError),patch.object(build,"prune_candidates",side_effect=AssertionError),contextlib.redirect_stdout(io.StringIO()):
            build.cmd_build(api,a,build.UBUNTU_2404)
        self.assertEqual(create.call_args.args[2]["checksum"], self.release["ubuntu_sha256"])
        self.assertEqual([c.kwargs["tags"] for c in api.call.call_args_list if "tags" in c.kwargs],["proxcloud;pc-runner-candidate"])

    def test_boot_and_sanitizer_agree(self):
        guest = (pathlib.Path(build.HERE)/"packer/scripts/runner.sh").read_text()
        self.assertIn(vm_sanitize.RUNNER_CLOUD.decode()+"EOF\n", guest)
        for required in ["/proc/swaps", "pc-runner-life-", "AccuracySec=1s", "--on-boot=", "pc-runner-deadline.timer", "PathChanged=/run/pc-runner/jit", "mkdir spent", "rm -f jit", "--jitconfig", "StandardOutput=null", "BUILDX_CONFIG=", "buildkitd.default.toml"]:
            self.assertIn(required,guest)
        self.assertNotIn("dirty_ratio",guest)
        self.assertIn("/opt/actions-runner/.credentials*",vm_sanitize.native_patterns(runner.SLUG))
        self.assertIn("/etc/cloud/cloud.cfg.d/*",vm_sanitize.native_patterns("ubuntu-2404"))
