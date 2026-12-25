#!/usr/bin/env python3
"""Replace the setuptools 70.3.0 code that pip 26.3 vendors with the same code of setuptools 81.0.0.

Run it with the Python whose pip has to change, right after pip 26.3 was installed.

Why: pip vendors one package of setuptools, pkg_resources, from 70.3.0 and lists that version in its SBOM
(pip/_vendor/bom.cdx.json). CVE-2025-47273 is fixed in setuptools 78.1.1, and no pip release vendors a fixed one:
26.3.1 and pip's main branch still name 70.3.0.
How: pkg_resources comes from the setuptools 81.0.0 wheel (pinned sha256), the last line that ships it. Its imports
change as pip's own vendoring changes them (IMPORTS below). vendor.txt, the SBOM and pip's RECORD then say 81.0.0,
because that is the version of the code. Removing the package is no way out: pip itself needs it on Python 3.11 and
later only on request, but pip-tools imports it from pip at every start.
Any pip other than 26.3 with setuptools 70.3.0 stops the build here, so a new pip cannot skip this silently. Remove
this file and its lines in the Dockerfiles when a pip release vendors setuptools 78.1.1 or later, or none (pip plans
to drop it in 27.0: https://github.com/pypa/pip/issues/13317).
"""

import base64
import csv
import hashlib
import io
import json
import os
from pathlib import Path
import py_compile
import subprocess
import sys
import tempfile
import zipfile

PIP, OLD, NEW = "26.3", "70.3.0", "81.0.0"
WHEEL_SHA256 = "fdd925d5c5d9f62e4b74b30d6dd7828ce236fd6ed998a08d81de62ce5a6310d6"
MODULE = "pip/_vendor/pkg_resources/__init__.py"
VENDOR_TXT, SBOM = "pip/_vendor/vendor.txt", "pip/_vendor/bom.cdx.json"
# (text in setuptools 81.0.0, text in pip). Each must be there exactly once.
IMPORTS = (
    # pip has no setuptools/_vendor folder, and must not touch the modules of the program that imports it.
    ("sys.path.extend(((vendor_path := os.path.join(os.path.dirname(os.path.dirname(__file__)), 'setuptools', "
     "'_vendor')) not in sys.path) * [vendor_path])  # fmt: skip\n"
     "# workaround for #4476\nsys.modules.pop('backports', None)\n", ""),
    ("import packaging.markers\nimport packaging.requirements\nimport packaging.specifiers\nimport packaging.utils\n"
     "import packaging.version\n",
     "import pip._vendor.packaging.markers\nimport pip._vendor.packaging.requirements\n"
     "import pip._vendor.packaging.specifiers\nimport pip._vendor.packaging.utils\n"
     "import pip._vendor.packaging.version\nfrom pip._vendor import packaging\n"),
    ("from jaraco.text import ", "from pip._internal.utils._jaraco_text import "),
    ("from platformdirs import ", "from pip._vendor.platformdirs import "),
    # pip removes this warning too (https://github.com/pypa/pip/issues/12243).
    ('warnings.warn(\n    "pkg_resources is deprecated as an API. "\n'
     '    "See https://setuptools.pypa.io/en/latest/pkg_resources.html. "\n'
     '    "The pkg_resources package is slated for removal as early as "\n'
     '    "2025-11-30. Refrain from using this package or pin to "\n'
     '    "Setuptools<81.",\n    UserWarning,\n    stacklevel=2,\n)\n', ""),
)


def replace_once(text, old, new):
    if text.count(old) != 1:
        raise SystemExit(f"pip-vendored-setuptools: expected exactly once, found {text.count(old)} times: {old[:80]!r}")
    return text.replace(old, new)


def download():
    """pkg_resources/__init__.py of the pinned setuptools wheel; pip checks the hash."""
    with tempfile.TemporaryDirectory() as work:
        wanted = Path(work, "requirements.txt")
        wanted.write_text(f"setuptools=={NEW} --hash=sha256:{WHEEL_SHA256}\n", encoding="utf-8")
        subprocess.run([sys.executable, "-m", "pip", "download", "--quiet", "--no-cache-dir", "--no-deps",
                        "--only-binary=:all:", "--require-hashes", "-d", work, "-r", str(wanted)], check=True)
        with zipfile.ZipFile(Path(work, f"setuptools-{NEW}-py3-none-any.whl")) as wheel:
            return wheel.read("pkg_resources/__init__.py").decode("utf-8")


def apply(site, source):
    """Change the pip in the folder site (site-packages) to vendor source, the module of setuptools NEW."""
    record = site / f"pip-{PIP}.dist-info/RECORD"
    if not record.is_file():
        raise SystemExit(f"pip-vendored-setuptools: pip {PIP} is not installed in {site}")
    for old, new in IMPORTS:
        source = replace_once(source, old, new)
    vendored = replace_once((site / VENDOR_TXT).read_text(encoding="utf-8"),
                            f"setuptools=={OLD}\n", f"setuptools=={NEW}\n")
    sbom = json.loads((site / SBOM).read_text(encoding="utf-8"))
    refs = [part["bom-ref"] for part in sbom["components"] if part["name"] == "setuptools"]
    if refs != [f"pkg:pypi/setuptools@{OLD}"]:
        raise SystemExit(f"pip-vendored-setuptools: the SBOM of pip lists {refs}")
    for part in sbom["components"]:
        if part["name"] == "setuptools":
            part["version"] = NEW
    sbom["version"] += 1  # CycloneDX: a changed document gets the next number
    # The reference of the component is also its purl and its name in the dependency list.
    changed = {MODULE: source, VENDOR_TXT: vendored,
               SBOM: json.dumps(sbom, indent=2).replace(refs[0], f"pkg:pypi/setuptools@{NEW}") + "\n"}
    for name, text in changed.items():
        (site / name).write_text(text, encoding="utf-8")
    rows = list(csv.reader(io.StringIO(record.read_text(encoding="utf-8"))))
    for row in rows:
        if row[0] in changed:
            data = (site / row[0]).read_bytes()
            digest = base64.urlsafe_b64encode(hashlib.sha256(data).digest()).rstrip(b"=").decode()
            row[1:] = [f"sha256={digest}", str(len(data))]
            del changed[row[0]]
    if changed:
        raise SystemExit(f"pip-vendored-setuptools: not in RECORD: {sorted(changed)}")
    with record.open("w", encoding="utf-8", newline="") as handle:
        csv.writer(handle, lineterminator="\n").writerows(rows)
    py_compile.compile(str(site / MODULE), doraise=True)


def main():
    import pip

    apply(Path(pip.__file__).resolve().parent.parent, download())
    # pip with the new code in use (the setting selects pkg_resources up to Python 3.13), and the names pip-tools imports.
    subprocess.run([sys.executable, "-m", "pip", "list", "--quiet"], check=True, stdout=subprocess.DEVNULL,
                   env=dict(os.environ, _PIP_USE_IMPORTLIB_METADATA="0"))
    subprocess.run([sys.executable, "-W", "error", "-c",
                    "from pip._internal.metadata.pkg_resources import Distribution\n"
                    "from pip._vendor.pkg_resources import Requirement, get_distribution\n"
                    f"assert get_distribution('pip').version == '{PIP}'\n"
                    "assert '1.5' in Requirement.parse('a>=1; python_version > \"3\"')"], check=True)
    print(f"pip-vendored-setuptools: pip {PIP} of {sys.executable} now vendors setuptools {NEW}")


if __name__ == "__main__":
    main()
