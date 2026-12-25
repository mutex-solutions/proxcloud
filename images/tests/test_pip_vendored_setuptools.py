"""Offline checks of deploy/templates/common/pip-vendored-setuptools.py: the change it makes to a pip, and that every
template that installs pip runs it. The image builds run it on a real pip."""
import base64
import csv
import hashlib
import importlib.util
import json
import pathlib
import re
import tempfile
import unittest

ROOT = pathlib.Path(__file__).resolve().parents[2]
TEMPLATES = ROOT / "deploy/templates"
SPEC = importlib.util.spec_from_file_location("pip_vendored_setuptools", TEMPLATES / "common/pip-vendored-setuptools.py")
KIT = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(KIT)
RUN = "/opt/proxcloud-pip/pip-vendored-setuptools.py"
# What the script changes in setuptools 81.0.0, with one line of its own after it.
SOURCE = "".join(old + ("yield_lines\n" if old.startswith("from jaraco") else "user_cache_dir\n" if old.startswith("from platformdirs") else "")
                 for old, _ in KIT.IMPORTS) + "VERSION = 81\n"


def fake_pip(site, version="26.3", vendored="70.3.0", listed=None):
    """A pip whose vendor.txt names setuptools vendored, and whose SBOM names listed (the same by default)."""
    listed = listed or vendored
    ref = f"pkg:pypi/setuptools@{listed}"
    sbom = {"bomFormat": "CycloneDX", "version": 1,
            "components": [{"bom-ref": "pkg:pypi/rich@15.0.0", "name": "rich", "purl": "pkg:pypi/rich@15.0.0", "version": "15.0.0"},
                           {"bom-ref": ref, "name": "setuptools", "purl": ref, "version": listed}],
            "dependencies": [{"ref": "bom-ref:pip", "dependsOn": ["pkg:pypi/rich@15.0.0", ref]}, {"ref": ref}]}
    files = {KIT.MODULE: "VERSION = 70\n", KIT.VENDOR_TXT: f"rich==15.0.0\nsetuptools=={vendored}\n",
             KIT.SBOM: json.dumps(sbom), "pip/__init__.py": "\n"}
    info = f"pip-{version}.dist-info/RECORD"
    for name, text in files.items():
        (site / name).parent.mkdir(parents=True, exist_ok=True)
        (site / name).write_text(text)
    (site / info).parent.mkdir()
    (site / info).write_text("".join(f"{name},sha256=old,1\n" for name in files) + f"{info},,\n")
    return site / info


class PipVendoredSetuptoolsTests(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.site = pathlib.Path(temp.name)

    def test_code_sbom_and_record_change_together(self):
        record = fake_pip(self.site)
        KIT.apply(self.site, SOURCE)
        module = (self.site / KIT.MODULE).read_text()
        self.assertIn("VERSION = 81", module)
        self.assertNotRegex(module, r"(?m)^(import packaging|from jaraco|from platformdirs|sys\.|warnings\.)")
        self.assertEqual((self.site / KIT.VENDOR_TXT).read_text(), "rich==15.0.0\nsetuptools==81.0.0\n")
        text = (self.site / KIT.SBOM).read_text()
        sbom, new = json.loads(text), "pkg:pypi/setuptools@81.0.0"
        self.assertNotIn("70.3.0", text)
        self.assertEqual(sbom["components"], [
            {"bom-ref": "pkg:pypi/rich@15.0.0", "name": "rich", "purl": "pkg:pypi/rich@15.0.0", "version": "15.0.0"},
            {"bom-ref": new, "name": "setuptools", "purl": new, "version": "81.0.0"}])
        self.assertEqual(sbom["dependencies"], [{"ref": "bom-ref:pip", "dependsOn": ["pkg:pypi/rich@15.0.0", new]}, {"ref": new}])
        rows = {row[0]: row[1:] for row in csv.reader(record.read_text().splitlines())}
        self.assertEqual(rows["pip/__init__.py"], ["sha256=old", "1"])
        for name in (KIT.MODULE, KIT.VENDOR_TXT, KIT.SBOM):
            data = (self.site / name).read_bytes()
            digest = base64.urlsafe_b64encode(hashlib.sha256(data).digest()).rstrip(b"=").decode()
            self.assertEqual(rows[name], ["sha256=" + digest, str(len(data))])

    def test_another_pip_stops_the_build_and_changes_nothing(self):
        for label, arguments in (("a newer pip", {"version": "26.3.1"}),
                                 ("a pip that vendors another setuptools", {"vendored": "80.9.0"}),
                                 ("an SBOM that names another setuptools than vendor.txt", {"listed": "80.9.0"})):
            with self.subTest(label), tempfile.TemporaryDirectory() as temp:
                fake_pip(pathlib.Path(temp), **arguments)
                with self.assertRaises(SystemExit):
                    KIT.apply(pathlib.Path(temp), SOURCE)
                self.assertEqual(pathlib.Path(temp, KIT.MODULE).read_text(), "VERSION = 70\n")

    def test_a_changed_file_that_record_does_not_list_stops_the_build(self):
        record = fake_pip(self.site)
        record.write_text("".join(line for line in record.read_text().splitlines(True) if not line.startswith(KIT.SBOM)))
        with self.assertRaisesRegex(SystemExit, "not in RECORD.*bom.cdx.json"):
            KIT.apply(self.site, SOURCE)

    def test_every_import_must_be_found(self):
        fake_pip(self.site)
        for old, _ in KIT.IMPORTS:
            with self.subTest(old=old[:40]), self.assertRaises(SystemExit):
                KIT.apply(self.site, SOURCE.replace(old, ""))
        self.assertEqual((self.site / KIT.MODULE).read_text(), "VERSION = 70\n")

    def test_every_template_that_installs_pip_runs_the_script_with_the_same_python(self):
        found = 0
        for dockerfile in sorted(TEMPLATES.glob("*/Dockerfile*")):
            text = dockerfile.read_text()
            instructions = re.sub(r"\\\n", " ", re.sub(r"(?m)^#.*\n", "", text))
            for run in re.findall(r"(?m)^RUN .*pip==.*$", instructions):
                steps = [step.split() for step in run.removeprefix("RUN ").split("&&")]
                for index, step in enumerate(steps):
                    pins = [word for word in step if word.startswith("pip==")]
                    if not pins:
                        continue
                    found += 1
                    with self.subTest(dockerfile=dockerfile.parent.name + "/" + dockerfile.name, python=step[0]):
                        self.assertEqual(pins, ["pip==" + KIT.PIP])
                        # The same RUN: no layer holds the old copy.
                        self.assertEqual(steps[index + 1], [step[0], RUN])
                        self.assertIn("COPY common/pip-vendored-setuptools.py /opt/proxcloud-pip/\n", text)
        self.assertEqual(found, 5)  # base, controlled base, browser, code-interpreter and its server


if __name__ == "__main__":
    unittest.main()
