#!/usr/bin/env python3
"""The images with the NVIDIA driver: the licence question of build.py, the script both images run, and the command
proxcloud-gpu that it installs, with fakes for apt, dpkg and modinfo. No package, card, PVE or network is used.

Run: python3 -m unittest discover -s images/tests -v
"""
import contextlib
import importlib.util
import io
import json
import os
from pathlib import Path
import re
import signal
import subprocess
import tempfile
import time
import unittest
from unittest.mock import patch

IMAGES = Path(__file__).resolve().parents[1]
SPEC = importlib.util.spec_from_file_location("nvidia_build", IMAGES / "build.py")
build = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(build)
SLUGS = ("ubuntu-2404-nvidia", "ubuntu-2604-nvidia")
DRIVER = (IMAGES / "packer/scripts/nvidia.sh").read_text()
SERVER = (IMAGES / "packer/scripts/nvidia-server.sh").read_text()
COMMAND = DRIVER.split("cat > /usr/local/sbin/proxcloud-gpu <<'END'\n", 1)[1].split("\nEND\n", 1)[0] + "\n"

# One program for apt-get, apt-cache, apt-mark, dpkg-query and modinfo, over a state file. It refuses what apt refuses, and
# apt-cache speaks French unless it is told not to. state["broken"] names a read of apt-cache that fails.
FAKE = r'''#!/usr/bin/env python3
import json, os, re, sys, time
root = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
name, args = os.path.basename(sys.argv[0]), sys.argv[1:]
state = json.load(open(root + "/state"))
installed, archive, held = state["installed"], state["archive"], state["held"]
def save():
    json.dump(state, open(root + "/state.new", "w"))
    os.rename(root + "/state.new", root + "/state")
if name == "dpkg-query":
    assert args == ["-W", "-f", "${db:Status-Abbrev}${Package}\\n"], args
    for package, (status, _) in sorted(installed.items()):
        print(("h" + status[1:] if package in held else status) + package)
elif name == "modinfo":
    kernel = args[args.index("-k") + 1]
    if kernel not in state["modules"]:
        sys.exit(1)
    print(state["modules"][kernel])
elif name == "apt-cache" and " ".join(args).startswith(tuple(state.get("broken", []))):
    sys.exit(100)
elif name == "apt-cache" and args[0] == "policy":
    version = archive.get(args[1], [installed.get(args[1], [0, "(none)"])[1]])[0]
    words = "Installed: x|Candidate: %s|Version table:" if os.environ.get("LC_ALL") == "C" else "Installe : x|Candidat : %s|Table de version :"
    print(args[1] + ":\n  " + (words % version).replace("|", "\n  "))
elif name == "apt-cache":
    package, version = args[1].split("=")
    assert archive[package][0] == version
    print("Package: %s\nVersion: %s\nProvides: %s" % (package, version, archive[package][1]))
elif name == "apt-mark":
    assert args[0] in ("hold", "unhold") and args[1:]
    state["held"] = sorted(set(held) | set(args[1:])) if args[0] == "hold" else sorted(set(held) - set(args[1:]))
    save()
elif name == "apt-get" and "install" in args:
    wanted = args[args.index("--only-upgrade") + 1:]
    if set(wanted) & set(held):
        sys.exit("E: Held packages were changed and -y was used without --allow-change-held-packages.")
    state["asked"] = wanted
    save()
    time.sleep(state.get("sleep", 0))
    if state.get("fail"):
        sys.exit(100)
    for package in wanted:
        installed[package] = ["ii ", archive.get(package, installed[package])[0 if package in archive else 1]]
    if "linux-image-virtual" in wanted:
        kernel = "-".join(re.split(r"[-.](?=[0-9]+$)", archive["linux-image-virtual"][0])[:-1]) + "-generic"
        open(root + "/boot/vmlinuz-" + kernel, "w").close()
        state["modules"][kernel] = state.get("wrong") or re.search(r"\(= ([0-9.]+)", archive[state["meta"]][1])[1]
    libs = next(p for p in wanted if p.startswith("libnvidia-compute-"))
    os.remove(root + "/lib/libnvidia-ml.so.1")
    os.symlink("libnvidia-ml.so." + installed[libs][1].split("-")[0], root + "/lib/libnvidia-ml.so.1")
    save()
'''


class KubernetesArchive(unittest.TestCase):
    """apt does not see the Kubernetes archive of a node image while the driver goes in, and no file of the machine moves."""

    def test_apt_reads_the_other_sources(self):
        part = "sources=$(mktemp -d)\n" + DRIVER.split("sources=$(mktemp -d)\n", 1)[1].split("\napt update -qq\n", 1)[0]
        for kube in ("kubernetes.sources", "kubernetes.list", None):
            for end in (0, 100):
                with self.subTest(kube=kube, end=end), tempfile.TemporaryDirectory() as d:
                    etc, tmp, fake = Path(d, "etc"), Path(d, "tmp"), Path(d, "bin/apt-get")
                    for made in (etc, tmp, fake.parent):
                        made.mkdir()
                    fake.write_text('#!/bin/sh\nls "${2#*=}"\necho "$1 $3 $4"\nexit %d\n' % end)
                    fake.chmod(0o755)
                    (etc / "ubuntu.sources").write_text("URIs: http://archive.ubuntu.com/ubuntu/\n")
                    if kube:
                        (etc / kube).write_text("URIs: https://pkgs.k8s.io/core:/stable:/v1.36/deb/\n")
                    before = sorted(os.listdir(etc))
                    script = ("set -eu\n%s\napt update -qq\necho > '%s/nvidia.sources'\napt install x\n"
                              % (part.replace("/etc/apt/sources.list.d", str(etc)), etc))
                    run = subprocess.run(["sh", "-c", script], capture_output=True, text=True,
                                         env=dict(os.environ, TMPDIR=str(tmp), PATH="%s:%s" % (fake.parent, os.environ["PATH"])))
                    want = "ubuntu.sources\n-o update -qq\n"
                    if end == 0:
                        want, before = want + "nvidia.sources\nubuntu.sources\n-o install x\n", sorted(before + ["nvidia.sources"])
                    self.assertEqual((run.returncode, run.stdout, run.stderr), (end, want, ""))
                    self.assertEqual((sorted(os.listdir(etc)), os.listdir(tmp)), (before, []))

    def test_every_call_of_the_script_goes_that_way(self):
        body = DRIVER.split("\napt update -qq\n", 1)[1].split("cat > /usr/local/sbin/proxcloud-gpu", 1)[0]
        self.assertNotRegex(body, r"(?m)^\s*apt-get ")

class CommandTests(unittest.TestCase):
    """proxcloud-gpu on a machine as nvidia.sh leaves it on each release, with a newer kernel and driver published."""

    def machine(self, release, **change):
        old, new, kernel = {"24.04": ("6.8.0-155", "6.8.0-163", "155"), "26.04": ("7.0.0-48", "7.0.0-56", "48")}[release]
        root = Path(self.enterContext(tempfile.TemporaryDirectory()))
        for directory in ("bin", "boot", "lib"):
            (root / directory).mkdir()
        for tool in ("apt-get", "apt-cache", "apt-mark", "dpkg-query", "modinfo"):
            (root / "bin" / tool).write_text(FAKE)
            (root / "bin" / tool).chmod(0o755)
        text = COMMAND.replace("/boot/", str(root / "boot") + "/").replace("/usr/lib/x86_64-linux-gnu/", str(root / "lib") + "/")
        self.assertNotEqual(text, COMMAND)
        (root / "proxcloud-gpu").write_text(text)
        (root / "boot" / ("vmlinuz-%s-generic" % old)).touch()
        # An older kernel beside it, which sorts after the new one as text.
        (root / "boot" / "vmlinuz-6.8.0-9-generic").touch()
        (root / "boot" / "vmlinuz").symlink_to("vmlinuz-%s-generic" % old)
        for version in ("620.70.06", "620.80.01"):
            (root / "lib" / ("libnvidia-ml.so." + version)).touch()
        (root / "lib" / "libnvidia-ml.so.1").symlink_to("libnvidia-ml.so.620.70.06")
        ubuntu = "-0ubuntu0.%s.1" % release
        kernels, drivers = "%s.%s" % (old, kernel), "620.70.06" + ubuntu
        self.meta = "linux-modules-nvidia-620-server-open-generic"
        self.held = {"linux-headers-generic": kernels, "linux-headers-virtual": kernels, "linux-image-virtual": kernels, "linux-virtual": kernels,
                     self.meta: kernels, "libnvidia-cfg1-620-server": drivers, "libnvidia-compute-620-server": drivers,
                     "nvidia-compute-utils-620-server": drivers, "nvidia-headless-no-dkms-620-server-open": drivers,
                     "nvidia-kernel-common-620-server": drivers, "nvidia-kernel-source-620-server-open": drivers, "nvidia-utils-620-server": drivers,
                     # Of the branch too, added by the user: they need the driver of their own version.
                     "libnvidia-gl-620-server": drivers, "nvidia-fabricmanager-620": drivers}
        self.free = {"linux-base": "4.5", "linux-firmware": "2024", "linux-image-%s-generic" % old: kernels, "linux-modules-%s-generic" % old: kernels,
                     "linux-modules-nvidia-620-server-open-%s-generic" % old: kernels, "linux-headers-%s" % old: kernels,
                     "linux-image-6.8.0-9-generic": "6.8.0-9.9", "nvidia-firmware-620-server-620.70.06": drivers,
                     "nvidia-container-toolkit": "1.20.3-1", "nvidia-container-toolkit-base": "1.20.3-1", "libnvidia-container1": "1.20.3-1",
                     "libnvidia-container-tools": "1.20.3-1", "docker.io": "29", "openssl": "3",
                     # NVIDIA's name, but of no driver branch: like any other package.
                     "nvidia-cuda-toolkit": "12.4", "nvidia-cuda-dev": "12.4", "nvidia-settings": "510", "nvidia-prime": "0.8",
                     "libnvidia-egl-wayland1": "1.1", "libnvidia-ml-dev": "12.4"}
        kernels, drivers = "%s.%s" % (new, new.rsplit("-", 1)[1]), "620.80.01" + ubuntu
        archive = {p: [kernels, ""] for p in ("linux-headers-generic", "linux-headers-virtual", "linux-image-virtual", "linux-image-generic", "linux-virtual")}
        archive |= {p: [drivers, ""] for p in self.held if "nvidia" in p and p != self.meta}
        # "+1": the package was built again for the same kernel.
        archive[self.meta] = [kernels + "+1", "nvidia-dkms-620-server-open (= %s), nvidia-prebuilt-kernel" % drivers]
        state = {"installed": {p: ["ii ", v] for p, v in (self.held | self.free).items()}, "archive": archive, "held": [], "meta": self.meta,
                 "modules": {old + "-generic": "620.70.06"}}
        # Removed, with its configuration left: neither installed nor to be held.
        state["installed"]["nvidia-utils-580-server"] = ["rc ", "580"]
        state |= change
        (root / "state").write_text(json.dumps(state))
        self.root, self.old, self.new = root, old, new
        return root

    def state(self):
        return json.loads((self.root / "state").read_text())

    def change(self, **change):
        (self.root / "state").write_text(json.dumps(self.state() | change))

    def command(self):
        env = {k: v for k, v in os.environ.items() if k != "LC_ALL"} | {"LANG": "fr_FR.UTF-8", "PATH": "%s:%s" % (self.root / "bin", os.environ["PATH"])}
        return ["sh", str(self.root / "proxcloud-gpu")], env

    def run_command(self, what):
        command, env = self.command()
        return subprocess.run(command + [what], env=env, capture_output=True, text=True)

    def test_check_compares_the_kernel_that_boots_next_with_the_libraries(self):
        self.machine("24.04")
        self.assertEqual(self.run_command("check").returncode, 0)
        # A newer kernel without a module, and with the module of another driver.
        (self.root / "boot/vmlinuz-6.8.0-163-generic").touch()
        got = self.run_command("check")
        self.assertEqual((got.returncode, got.stderr), (1, "proxcloud-gpu: kernel 6.8.0-163-generic has NVIDIA module none, the libraries are 620.70.06\n"))
        self.change(modules={"6.8.0-163-generic": "620.80.01"})
        got = self.run_command("check")
        self.assertEqual((got.returncode, got.stderr), (1, "proxcloud-gpu: kernel 6.8.0-163-generic has NVIDIA module 620.80.01, the libraries are 620.70.06\n"))

    def test_hold_takes_kernel_and_driver_and_leaves_what_must_stay_removable_or_upgradable(self):
        for release in ("24.04", "26.04"):
            with self.subTest(release=release):
                self.machine(release)
                for _ in range(2):  # the second one finds everything held, as the unit does at every boot
                    self.assertEqual(self.run_command("hold").returncode, 0)
                    self.assertEqual(self.state()["held"], sorted(self.held))
                # What a power cut in the middle of an upgrade leaves half installed is held too.
                installed = self.state()["installed"]
                installed["linux-image-virtual"][0], installed["libnvidia-compute-620-server"][0] = "iU ", "iF "
                self.change(installed=installed, held=[])
                self.assertEqual(self.run_command("hold").returncode, 0)
                self.assertEqual(self.state()["held"], sorted(self.held))

    def test_upgrade_moves_both_and_holds_them_again(self):
        for release in ("24.04", "26.04"):
            with self.subTest(release=release):
                self.machine(release)
                self.run_command("hold")
                got = self.run_command("upgrade")
                self.assertEqual(got.returncode, 0, got.stderr)
                state = self.state()
                self.assertEqual(sorted(state["asked"]), sorted(self.held))  # and no other package
                self.assertEqual(state["held"], sorted(self.held))
                self.assertTrue((self.root / ("boot/vmlinuz-%s-generic" % self.new)).exists())
                self.assertEqual(state["installed"]["nvidia-utils-620-server"][1].split("-")[0], "620.80.01")
                self.assertEqual(self.run_command("check").returncode, 0)
                self.assertIn("reboot", got.stdout)

    def test_upgrade_changes_nothing_until_one_set_is_published(self):
        def set_back(archive, *packages):
            for package in packages:
                del archive[package]  # the archive has what is installed

        def other_module(archive):
            archive[self.meta][1] = archive[self.meta][1].replace("620.80.01", "620.70.06")
        for release in ("24.04", "26.04"):
            for name, change in (
                    ("a newer kernel, and the driver is as it was", lambda a: (set_back(a, *(p for p in self.held if "nvidia" in p and p != self.meta)),
                                                                               a.__setitem__(self.meta, [self.held[self.meta], "nvidia-dkms-620-server-open (= %s)" % self.held["nvidia-utils-620-server"]]))),
                    ("a newer kernel, its module is not there yet", lambda a: a.__setitem__(self.meta, [self.held[self.meta], "nvidia-dkms-620-server-open (= %s)" % self.held["nvidia-utils-620-server"]])),
                    # apt is content with this one: the module asks for the driver's files only in "at least" its version.
                    ("newer libraries over the module of the driver before", other_module),
                    ("the same kernel with newer libraries", lambda a: (set_back(a, "linux-image-virtual", "linux-virtual"),
                                                                      a.__setitem__("linux-image-generic", [self.held["linux-image-virtual"], ""]),
                                                                      a.__setitem__(self.meta, [self.held[self.meta], "nvidia-dkms-620-server-open (= %s)" % self.held["nvidia-utils-620-server"]]))),
                    ("a newer module, the libraries are not there yet", lambda a: set_back(a, "libnvidia-compute-620-server"))):
                with self.subTest(release=release, archive=name):
                    self.machine(release)
                    self.run_command("hold")
                    archive = self.state()["archive"]
                    change(archive)
                    self.change(archive=archive)
                    before = self.state()
                    got = self.run_command("upgrade")
                    self.assertEqual(got.returncode, 1)
                    self.assertIn("not published as one set yet. Nothing was changed", got.stderr)
                    self.assertEqual(self.state(), before)

    def test_upgrade_changes_nothing_when_apt_cache_does_not_say_what_there_is(self):
        """Two answers that are missing are no pair. The module here is of another driver than the libraries: each read that
        fails, or says nothing, would let them in if it counted as an answer."""
        policy = "policy " + "linux-modules-nvidia-620-server-open-generic", "policy linux-image-generic", "policy libnvidia-compute-620-server"
        for release in ("24.04", "26.04"):
            for broken in ([policy[0]], [policy[1]], [policy[2]], ["show "], [policy[2], "show "], ["policy "], ["policy ", "show "],
                           "no candidate", "no Provides", "two drivers"):
                with self.subTest(release=release, broken=broken):
                    self.machine(release)
                    self.run_command("hold")
                    archive = self.state()["archive"]
                    archive[self.meta][1] = archive[self.meta][1].replace("620.80.01", "620.70.06")
                    if broken == "no candidate":
                        for package in (self.meta, "linux-image-generic", "libnvidia-compute-620-server"):
                            archive[package][0] = "(none)"
                    elif broken == "no Provides":
                        archive[self.meta][1] = "nvidia-prebuilt-kernel"
                    elif broken == "two drivers":
                        archive[self.meta][1] += "\nProvides: nvidia-dkms-620-server-open (= %s)" % archive["libnvidia-compute-620-server"][0]
                    self.change(archive=archive, broken=broken if isinstance(broken, list) else [])
                    before = self.state()
                    got = self.run_command("upgrade")
                    self.assertEqual(got.returncode, 1)
                    self.assertIn("apt-cache does not say which kernel, NVIDIA module and libraries there are. Nothing was changed.", got.stderr)
                    self.assertEqual(self.state(), before)

    def test_a_hold_of_the_user_and_other_packages_of_nvidia_are_left_alone(self):
        own = ["docker.io", "nvidia-cuda-toolkit"]
        self.machine("24.04", held=own)
        for what, held in (("hold", own + list(self.held)), ("upgrade", own + list(self.held)), ("unhold", own)):
            got = self.run_command(what)
            self.assertEqual((got.returncode, self.state()["held"]), (0, sorted(held)), (what, got.stderr))

    def test_an_upgrade_that_ends_without_a_pair_says_do_not_reboot(self):
        self.machine("26.04", wrong="620.70.06")
        self.run_command("hold")
        got = self.run_command("upgrade")
        self.assertEqual(got.returncode, 1)
        self.assertIn("kernel 7.0.0-56-generic has NVIDIA module 620.70.06, the libraries are 620.80.01\nDo not reboot", got.stderr)
        self.assertEqual(self.state()["held"], sorted(self.held))

    def test_the_hold_is_back_after_an_upgrade_that_failed_or_was_stopped(self):
        self.machine("26.04", fail=True)
        self.run_command("hold")
        self.assertNotEqual(self.run_command("upgrade").returncode, 0)
        self.assertEqual((sorted(self.state()["asked"]), self.state()["held"]), (sorted(self.held), sorted(self.held)))
        for number in (signal.SIGTERM, signal.SIGINT, signal.SIGHUP):
            with self.subTest(signal=number):
                self.machine("26.04", sleep=1)
                self.run_command("hold")
                command, env = self.command()
                running = subprocess.Popen(command + ["upgrade"], env=env, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
                while "asked" not in self.state():
                    time.sleep(0.02)
                self.assertEqual(self.state()["held"], [])
                running.send_signal(number)
                self.assertNotEqual(running.wait(20), 0)
                self.assertEqual(self.state()["held"], sorted(self.held))

    def test_a_machine_without_the_module_package_is_told_so(self):
        self.machine("24.04")
        installed = self.state()["installed"]
        del installed[self.meta]
        self.change(installed=installed)
        got = self.run_command("upgrade")
        self.assertEqual(got.returncode, 1)
        self.assertIn("expected one linux-modules-nvidia and one libnvidia-compute package, found: libnvidia-compute-620-server", got.stderr)
        self.assertNotIn("asked", self.state())
        self.assertEqual(self.run_command("remove").returncode, 2)


class ScriptTests(unittest.TestCase):
    def test_a_node_image_whose_packages_are_all_held(self):
        # image-builder holds every package of a node image. apt then refuses `install curl` as soon as a newer curl needs a
        # newer library: "Unable to satisfy dependencies", seen on ubuntu-2604-k8s-1.35.12.
        self.assertRegex(DRIVER, r"(?m)^apt -y -qq install --no-upgrade ca-certificates curl gpg$")

    def test_one_script_for_both_releases_and_the_hold_last(self):
        for slug in SLUGS:
            self.assertEqual((IMAGES / "packer/os" / (slug + ".pkrvars.hcl")).read_text(),
                             'ssh_username = "ubuntu"\nscripts      = ["scripts/base.sh", "scripts/nvidia.sh", "scripts/nvidia-server.sh", "scripts/cleanup.sh"]\n')
        # The build has no card: the script ends in the comparison of the files. A failing command stops it by itself,
        # because a customer runs it without `sh -eu`.
        self.assertTrue(DRIVER.endswith("\nproxcloud-gpu check\n"))
        self.assertTrue(SERVER.endswith("\nproxcloud-gpu hold\n"))
        for script in (DRIVER, SERVER, COMMAND):
            self.assertRegex(script, r"(?m)\A#!/bin/sh\n(?:#.*\n)+set -eu$")
        # Prebuilt modules only: nothing is compiled, in the build or at a kernel update.
        self.assertNotRegex(DRIVER, r"(?m)^apt .*(nvidia-dkms|nvidia-headless-\$|build-essential|linux-headers)")
        self.assertIn('BRANCH=${NVIDIA_BRANCH:-620-server-open}\n', DRIVER)
        # The toolkit: a pinned version, from a repository whose key is checked before apt reads it.
        self.assertRegex(DRIVER, r"(?m)^TOOLKIT=\$\{NVIDIA_TOOLKIT:-[0-9]+\.[0-9]+\.[0-9]+-1\}$")
        self.assertLess(DRIVER.index('[ "$fingerprint" = C95B321B61E88C1809C4F759DDCAE044F796ECB0 ] || {'), DRIVER.index("nvidia-container-toolkit.sources"))
        # NVIDIA's agreement is the package's "copyright". The file LICENSE beside it is about one list in the package.
        self.assertIn("https://www.nvidia.com/en-us/drivers/nvidia-license/ (also in /usr/share/doc/nvidia-kernel-common-*/copyright)", SERVER)
        # A tenant may run it on a server with his own Docker, whose data only the template build removes.
        self.assertNotIn("/var/lib/docker", DRIVER + SERVER)
        self.assertRegex((IMAGES / "packer/scripts/cleanup.sh").read_text(),
                         r"(?m)^if \[ -d /var/lib/docker \]; then\n  systemctl stop docker\.socket docker\.service containerd\.service\n"
                         r'  if \[ "\$\{PC_PRIVATE_RUNNER_BUILD:-\}" = 1 \]; then\n(?:(?!  else$).+\n)+'
                         r"  else\n    rm -rf /var/lib/docker /var/lib/containerd\n  fi\nfi$")

    def test_another_ubuntu_or_kernel_is_refused(self):
        system = DRIVER[DRIVER.index('case "$ID $VERSION_ID" in'):DRIVER.index("esac") + 4]
        flavour = DRIVER[DRIVER.index('[ "$(ls /boot/vmlinuz-[0-9]*'):DRIVER.index("# A Kubernetes node image")]  # before anything is installed
        for os_id, version, want in (("ubuntu", "24.04", 0), ("ubuntu", "26.04", 0), ("ubuntu", "22.04", 1), ("debian", "13", 1)):
            got = subprocess.run(["sh", "-eu", "-c", "ID=%s VERSION_ID=%s PRETTY_NAME=it\n%s" % (os_id, version, system)], capture_output=True, text=True)
            self.assertEqual(got.returncode, want, (os_id, version, got.stderr))
        for kernels, want in ((["6.8.0-155-generic", "6.8.0-163-generic"], 0), (["6.8.0-163-generic", "6.8.0-1019-kvm"], 1), (["6.8.0-1019-aws"], 1)):
            with tempfile.TemporaryDirectory() as boot:
                for kernel in kernels:
                    (Path(boot) / ("vmlinuz-" + kernel)).touch()
                got = subprocess.run(["sh", "-eu", "-c", flavour.replace("/boot/", boot + "/")], capture_output=True, text=True)
                self.assertEqual(got.returncode, want, (kernels, got.stderr))


class LicenceTests(unittest.TestCase):
    def main(self, slug, *more, command="build"):
        argv = ["build.py", command, "--os", slug, "--node", "n", "--storage", "s", "--import-storage", "i",
                "--build-ip", "192.0.2.40/24", "--build-gateway", "192.0.2.1", *more]
        out, err = io.StringIO(), io.StringIO()
        with patch.object(build.sys, "argv", argv), patch.object(build, "PVE") as api, \
             patch.object(build, "cmd_build", side_effect=lambda *_: print(json.dumps({"os": slug, "built": False}))), \
             patch.object(build, "create_base", return_value=9200), \
             contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
            code = 0
            try:
                build.main()
            except SystemExit as e:
                code = e.code
        return code, out.getvalue(), err.getvalue(), api.called

    def test_a_driver_image_is_built_only_with_the_yes_and_says_whose_licence_applies(self):
        for slug in SLUGS:
            code, out, err, called = self.main(slug)
            self.assertEqual((code, out, called), (2, "", False))
            self.assertIn(build.NVIDIA_NOTICE, err)
            self.assertIn("--accept-nvidia-licence", err)
            code, out, err, called = self.main(slug, "--accept-nvidia-licence")
            self.assertEqual((code, called), (0, True))
            self.assertEqual(json.loads(out), {"os": slug, "built": False})  # stage 20 reads stdout as one JSON line
            self.assertEqual(err, build.NVIDIA_NOTICE + "\n")
            # The base is the vendor's image without a driver.
            self.assertEqual(self.main(slug, command="base")[0], 0)
        for slug in sorted(set(build.IMAGES) - set(SLUGS) - {"omarchy"}):
            code, _, err, _ = self.main(slug)
            self.assertEqual((code, err), (0, ""), slug)

    def test_the_portal_knows_the_slugs(self):
        go = (IMAGES.parent / "internal/cloud/pve/nvidia.go").read_text()
        pattern = re.search(r"nvidiaImage = regexp\.MustCompile\(`(.+)`\)", go)[1]
        self.assertEqual({slug for slug in build.IMAGES if re.search(pattern, slug)}, set(SLUGS))
        self.assertEqual({slug for slug in build.IMAGES if slug.endswith("-nvidia")}, set(SLUGS))


if __name__ == "__main__":
    unittest.main()
