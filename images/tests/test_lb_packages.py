#!/usr/bin/env python3
"""The load balancer's packages in the two images an appliance is cloned from (images/packer/scripts/lb-packages.sh).

The script runs as its own text under `sh -eu`, as Packer runs it, with the guest's commands replaced by a few lines
that answer from files. No network, no package manager, no VM.

Run: python3 -m unittest discover -s images/tests -p test_lb_packages.py -v
"""
from pathlib import Path
import re
import subprocess
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[2]
SCRIPT = ROOT / "images/packer/scripts/lb-packages.sh"
PACKAGES = ["haproxy", "socat", "keepalived", "iproute2", "nftables", "ipvsadm"]
# The guest: apt-get and systemctl list what they were asked; dpkg-query and systemctl answer from files a case writes.
STUBS = {
    "apt-get": '[ ! -e apt-fails ] || exit 100; echo "$*" >> apt-calls',
    "dpkg-query": 'for a; do p=$a; done; [ -e "dpkg-$p" ] && cat "dpkg-$p" || printf "install ok installed"',
    "systemctl": 'case "$1" in is-enabled) cat "enabled-$2" 2>/dev/null || echo disabled; [ ! -e "enabled-$2" ];; '
                 'is-active) [ -e "active-$3" ];; enable) echo enabled > "enabled-$2"; echo "$*" >> systemctl-calls;; '
                 '*) echo "$*" >> systemctl-calls;; esac',
    # The one file the script writes, by tee: kept here under its name, with the path it was written to.
    "tee": '[ ! -e tee-fails ] || exit 1; echo "$1" > tee-path; cat > "${1##*/}"',
    "df": ":",
}
BOOT_UNIT = "proxcloud-lb-haproxy.service"


def run(**files):
    """The script in a guest with these answers: (exit code, stderr, apt-get's calls, systemctl's calls)."""
    with tempfile.TemporaryDirectory() as tmp:
        root = Path(tmp)
        for command, does in STUBS.items():
            (root / command).write_text("#!/bin/sh\n" + does + "\n")
            (root / command).chmod(0o755)
        for name, content in files.items():
            (root / name.replace("_", "-", 1)).write_text(content)
        done = subprocess.run(["/bin/sh", "-eu", str(SCRIPT)], cwd=root, env={"PATH": tmp + ":/usr/bin:/bin"},
                              capture_output=True, text=True)  # The stubs first; cat is this machine's.
        read = lambda name: (root / name).read_text().splitlines() if (root / name).exists() else []  # noqa: E731
        run.unit = read("tee-path") + read(BOOT_UNIT)
        return done.returncode, done.stderr, read("apt-calls"), read("systemctl-calls")


class LBPackagesTests(unittest.TestCase):
    def test_only_the_two_appliance_images_run_it(self):
        listed = sorted(p.name.removesuffix(".pkrvars.hcl") for p in (ROOT / "images/packer/os").glob("*.pkrvars.hcl")
                        if "scripts/lb-packages.sh" in p.read_text())
        self.assertEqual(listed, ["debian-13", "ubuntu-2604"])
        for slug in listed:  # After the upgrade, whose package lists it uses, and before the cleanup.
            self.assertIn('scripts      = ["scripts/base.sh", "scripts/lb-packages.sh", "scripts/cleanup.sh"]\n',
                          (ROOT / "images/packer/os" / (slug + ".pkrvars.hcl")).read_text())

    def test_installs_the_packages_and_switches_the_services_off(self):
        code, stderr, apt, systemctl = run()
        self.assertEqual((code, stderr), (0, ""))
        self.assertEqual(apt, ["-y -qq install " + " ".join(PACKAGES)])
        # Off and not masked: the portal starts and enables a unit on an appliance, and cannot start a masked one.
        self.assertEqual(systemctl, ["disable --now haproxy.service keepalived.service", "enable " + BOOT_UNIT])
        code_lines = [line for line in SCRIPT.read_text().splitlines() if not line.lstrip().startswith("#")]
        self.assertFalse([line for line in code_lines if re.search(r"\bmask\b|apt-get update|systemctl enable (?!" + BOOT_UNIT + "$)", line)])

    def test_haproxy_starts_at_boot_only_on_an_appliance(self):
        # A portal before v0.20.0 starts HAProxy and does not enable it. The image's unit starts it at boot where the
        # configuration has the line every portal writes into its defaults (haproxyTimeouts), and nowhere else. No
        # file beside the configuration is the mark: the backup of an apply is gone after a change that went back,
        # and a customer may keep a file of that name.
        code, stderr, _, _ = run()
        self.assertEqual((code, stderr), (0, ""))
        mark = "  default-server inter 3s fall 2 rise 2"
        self.assertEqual(run.unit, [
            "/etc/systemd/system/" + BOOT_UNIT,
            "[Unit]",
            "Description=HAProxy of a ProxCloud load balancer appliance, started at boot",
            "",
            "[Service]",
            "Type=oneshot",
            'ExecCondition=/usr/bin/grep -qsxF "' + mark + '" /etc/haproxy/haproxy.cfg',
            "ExecStart=/usr/bin/systemctl --no-block start haproxy.service",
            "",
            "[Install]",
            "WantedBy=multi-user.target",
        ])
        self.assertNotIn("haproxy.cfg.old", "\n".join(run.unit))
        render = (ROOT / "internal/cloud/pve/lb.go").read_text()
        self.assertIn('haproxyConfig = "/etc/haproxy/haproxy.cfg"', render)
        # The renderer's defaults end in the line, as its own line: after the keepalive block, which ends in a newline.
        self.assertIn("` + haproxyKeepalive + `" + mark + "\n`\n", render)
        self.assertRegex(render, r"srvtcpka-cnt 3\n`\n")

    def test_a_half_prepared_image_never_becomes_a_template(self):
        # Under `sh -eu` any of these ends the Packer build before the template is made (docs/template-build-disk.md).
        cases = {
            "apt-get fails": ({"apt_fails": ""}, ""),
            "a package dpkg did not configure": ({"dpkg_keepalived": "install ok half-configured"}, "package keepalived is 'install ok half-configured'"),
            "a package that is not there": ({"dpkg_ipvsadm": ""}, "package ipvsadm is ''"),
            "HAProxy still enabled": ({"enabled_haproxy.service": "enabled\n"}, "haproxy.service is 'enabled', not disabled"),
            "keepalived masked": ({"enabled_keepalived.service": "masked\n"}, "keepalived.service is 'masked', not disabled"),
            "HAProxy still runs": ({"active_haproxy.service": ""}, "haproxy.service runs"),
            "the unit that starts HAProxy at an appliance's boot is not written": ({"tee_fails": ""}, ""),
        }
        for name, (files, says) in cases.items():
            with self.subTest(name=name):
                code, stderr, _, _ = run(**files)
                self.assertNotEqual(code, 0)
                self.assertIn(says, stderr)
                if says:
                    self.assertIn("template refused: ", stderr)


if __name__ == "__main__":
    unittest.main()
