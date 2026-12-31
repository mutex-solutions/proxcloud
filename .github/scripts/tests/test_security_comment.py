"""Offline fixtures only; renderer never downloads or executes scanner artifacts."""
from datetime import datetime, timedelta, timezone
import importlib.util
import json
from pathlib import Path
import sys
import tempfile
import unittest

SCRIPTS = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(SCRIPTS))
SPEC = importlib.util.spec_from_file_location("security_comment", SCRIPTS / "render_security_comment.py")
R = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(R)
SHA, IMAGE = "a" * 40, "sha256:" + "b" * 64
NOW = datetime(2026, 11, 12, tzinfo=timezone.utc)
URL = "https://github.com/owner/repo/actions/runs/123"


class CommentTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)

    def fixture(self, target="filesystem", vulns=(), source=SHA, age=0):
        artifact = "base-images" if target.startswith("base/") else ("template-images" if target.startswith("template/") else target)
        base = self.root / f"security-{artifact}-{SHA}"
        folder = base / ("bases" if artifact == "base-images" else "templates") / target.split("/")[1] if artifact in ("base-images", "template-images") else base
        folder.mkdir(parents=True, exist_ok=True)
        (base / "source-sha.txt").write_text(source + "\n")
        stamp = (NOW - timedelta(hours=age)).isoformat()
        (base / "db-metadata.json").write_text(json.dumps({"Version": 2, "UpdatedAt": stamp, "DownloadedAt": stamp}))
        image = target != "filesystem"
        data = {"SchemaVersion": 2, "ArtifactName": "ignored", "ArtifactType": "container_image" if image else "repository",
                "Metadata": {"ImageID": IMAGE, "OS": {"Family": "alpine", "Name": "3.23"}} if image else {},
                "Results": [{"Target": "untrusted/binary", "Class": "os-pkgs", "Type": "alpine", "Vulnerabilities": list(vulns)}]}
        (folder / "scan.json").write_text(json.dumps(data))
        (folder / "image-id.txt").write_text(IMAGE)
        return folder, data

    def vuln(self, identifier="CVE-2026-1001", severity="HIGH", package="pkg"):
        return {"VulnerabilityID": identifier, "Severity": severity, "PkgName": package,
                "InstalledVersion": "1", "FixedVersion": "2", "PrimaryURL": "https://nvd.nist.gov/vuln/detail/" + identifier}

    def render(self, **kwargs):
        return R.render(self.root, SHA, URL, "failure", "failure", "failure", now=NOW, **kwargs)

    def test_missing_and_source_mismatch_are_not_zero(self):
        self.assertIn("| filesystem | N/A", self.render())
        self.fixture(source="c" * 40)
        self.assertIn("INVALID evidence", self.render())

    def test_targets_the_change_detection_skipped_are_named_not_missing(self):
        self.fixture("api")
        body = self.render(not_run="web-client,template-images,api,../x,unknown")
        self.assertIn("| web-client | N/A | N/A | N/A | ➖ Not scanned in this run", body)
        self.assertEqual(body.count("| template/"), body.count("➖ Not scanned") - 1)
        self.assertIn("| api | 0 | 0", body)  # a report that exists is shown, whatever the list says
        self.assertIn("| filesystem | N/A | N/A | N/A | ⚠️ Missing / incomplete |", body)  # not listed: still missing
        self.assertIn("| base/go-builder | N/A | N/A | N/A | ⚠️ Missing", body)
        total = len(R.PRODUCTS) + len(R.TEMPLATES) + len(R.BASES)
        # 12 not scanned = web-client (the only product in not_run without a report) + the eleven templates.
        self.assertIn(f"Coverage: 1/{total} targets · 12 not scanned in this run", body)
        self.assertNotIn("not scanned in this run", self.render())

    def test_all_outputs_and_nested_template_paths(self):
        for name in (*R.PRODUCTS, *("template/" + n for n in R.TEMPLATES), *("base/" + n for n in R.BASES)):
            self.fixture(name)
        body = self.render()
        self.assertIn(f"Coverage: {len(R.PRODUCTS) + len(R.TEMPLATES) + len(R.BASES)}/"
                    f"{len(R.PRODUCTS) + len(R.TEMPLATES) + len(R.BASES)}", body)
        self.assertIn("| function-fetch | 0 | 0", body)
        self.assertIn("| template/gemini | 0 | 0", body)
        self.assertIn("| base/external-python | 0 | 0", body)
        self.assertIn("| base/metal3-ironic | 0 | 0", body)
        self.assertIn("| base/package-mariadb | 0 | 0", body)
        self.assertNotIn("all-clear for the whole supply chain.\n0", body)

    def test_the_ironic_engine_row_says_its_os_packages_are_not_scanned(self):
        for name in ("base/metal3-ironic", "base/go-builder"):
            folder, data = self.fixture(name)
            data["Metadata"]["OS"] = {"Family": "centos-stream", "Name": "9"}
            data["Results"] = [{"Target": "Python", "Class": "lang-pkgs", "Type": "python-pkg", "Packages": [{"Name": "ironic"}]}]
            (folder / "scan.json").write_text(json.dumps(data))
        body = self.render()
        self.assertIn("| base/metal3-ironic | 0 | 0 | 0 / 0 | ⚪ Scanned; gate separate; OS packages NOT scanned |", body)
        self.assertIn("| base/go-builder | N/A | N/A | N/A | ⚠️ INVALID evidence |", body)

    def test_dedup_and_critical_first_deterministic(self):
        high, critical = self.vuln(), self.vuln("CVE-2026-1002", "CRITICAL")
        self.fixture(vulns=[high, critical, high])
        body = self.render()
        self.assertIn("| filesystem | 1 | 1 | 2 / 0", body)
        self.assertLess(body.index("[CVE-2026-1002]"), body.index("[CVE-2026-1001]"))
        self.fixture(vulns=[critical, high])
        self.assertEqual(body, self.render())

    def test_html_mentions_markdown_and_unknown_ids_are_text(self):
        item = self.vuln("unknown@everyone", package="<script>@team`|[x](evil)\\\n" + "z" * 600)
        item["Title"] = "DO NOT PUBLISH TITLE"
        item["PrimaryURL"] = "https://evil.invalid/owned"
        self.fixture(vulns=[item])
        body = self.render()
        for forbidden in ("<script>", "@team", "@everyone", "DO NOT PUBLISH TITLE", "evil.invalid", "[x](evil)"):
            self.assertNotIn(forbidden, body)
        self.assertIn("&#64;", body)
        self.assertIn("&#96;", body)
        self.assertIn("…", body)

    def test_invalid_os_id_and_stale_database(self):
        folder, data = self.fixture("api", age=25)
        self.assertIn("| api | N/A", self.render())
        self.fixture("api")
        for metadata in ({"ImageID": IMAGE}, {"ImageID": "wrong", "OS": {"Family": "alpine", "Name": "3"}}):
            data["Metadata"] = metadata
            (folder / "scan.json").write_text(json.dumps(data))
            self.assertIn("| api | N/A", self.render())

    def test_symlink_and_size_limits(self):
        folder, _ = self.fixture()
        (folder / "scan.json").unlink()
        (folder / "scan.json").symlink_to(self.root / "outside.json")
        self.assertIn("INVALID evidence", self.render())
        self.assertRaises(ValueError, R.Evidence(self.root).read, "../outside")

    def test_large_template_inventory_keeps_findings_visible(self):
        folder, data = self.fixture("template/base", vulns=[self.vuln()])
        # Actual package-inclusive reports from the inherited base exceed 20 MiB.
        data["Results"][0]["Packages"] = [{"Name": "fixture", "Description": "x" * (20 * 1024 * 1024)}]
        (folder / "scan.json").write_text(json.dumps(data))
        body = self.render()
        self.assertIn("| template/base | 0 | 1 |", body)
        self.assertIn("CVE-2026-1001", body)
        self.assertNotIn("| template/base | N/A", body)

    def test_advisory_allowlist_rejects_injection(self):
        for url in ("https://github.com@evil.invalid/advisories/X", "https://nvd.nist.gov:443/vuln/detail/CVE-2026-1001", "https://github.com/advisories/x?q=a", "https://github.com/advisories/x\n", "https://github.com/../advisories/x", "https://pkg.go.dev/evil"):
            self.assertIsNone(R.advisory_url(url))
        self.assertEqual(R.advisory_url("https://pkg.go.dev/vuln/GO-2026-123"), "https://pkg.go.dev/vuln/GO-2026-123")
        self.assertRaises(ValueError, R.render, self.root, SHA, "https://evil.invalid/run", "success", "success", "success")

    def test_policy_sentence_describes_owner_policy(self):
        body = self.render()
        self.assertNotIn("including unfixed findings", body)
        for text in ("block on any HIGH/CRITICAL with a fixed version", "tracked", "until 2027-03-12 (UTC)",
                     "raw upstream/builder/donor/site-package bases are report-only", "missing, stale or incomplete base scan does",
                     "There is no exception for any finding", "Missing/invalid reports, stale DB and scanner failures block"):
            self.assertIn(text, body)
        # Until 2027-03-11 unfixed findings are still tracked.
        between = R.render(self.root, SHA, URL, "failure", "failure", "failure", now=datetime(2027, 1, 1, tzinfo=timezone.utc))
        self.assertIn("**tracked** (shown and counted here, not blocking) until 2027-03-12 (UTC)", between)
        self.assertNotIn("re-review deadline has passed", between)
        late = R.render(self.root, SHA, URL, "failure", "failure", "failure", now=datetime(2027, 3, 12, tzinfo=timezone.utc))
        self.assertIn("re-review deadline has passed", late)

    def test_unfixed_tracked_before_deadline_and_blocking_after(self):
        unfixed = dict(self.vuln("CVE-2026-2001", "CRITICAL"), FixedVersion="")
        self.fixture(vulns=[unfixed, self.vuln()])
        body = self.render()
        self.assertIn("| filesystem | 1 | 1 | 1 / 1 | 🔴 Blocking findings |", body)
        self.assertIn("⛔ Blocking: 1 · ⏳ Tracked (no fix): 1", body)
        self.assertIn("| filesystem | CRITICAL | ⏳ tracked, no fix (until 2027-03-12) |", body)
        self.assertLess(body.index("[CVE-2026-1001]"), body.index("[CVE-2026-2001]"))  # blocking first
        self.fixture(vulns=[unfixed])
        self.assertIn("| filesystem | 1 | 0 | 0 / 1 | 🟡 Tracked (no fix) only |", self.render())
        later = datetime(2027, 3, 12, tzinfo=timezone.utc)
        self.fixture(vulns=[unfixed])  # Same evidence; DB refreshed on the review date.
        stamp = later.isoformat()
        (self.root / f"security-filesystem-{SHA}" / "db-metadata.json").write_text(json.dumps({"Version": 2, "UpdatedAt": stamp, "DownloadedAt": stamp}))
        body = R.render(self.root, SHA, URL, "failure", "failure", "failure", now=later)
        self.assertIn("| filesystem | 1 | 0 | 0 / 1 | 🔴 Blocking findings |", body)
        self.assertIn("| filesystem | CRITICAL | ⛔ blocks |", body)

    def test_table_has_no_column_for_exceptions(self):
        self.fixture("template/base", vulns=[self.vuln()])
        body = self.render()
        self.assertIn("| Source / target | 🔴 Critical | 🟠 High | Fix available / no fix | Evidence status |\n|---|---:|---:|---:|---|\n", body)
        self.assertIn("| template/base | 0 | 1 | 1 / 0 | 🔴 Blocking findings |", body)
        self.assertNotIn("Owner-approved", body)

    def test_raw_base_findings_are_report_only(self):
        unfixed = dict(self.vuln("CVE-2026-3001", "CRITICAL"), FixedVersion="")
        folder, data = self.fixture("base/go-builder", vulns=[self.vuln(), unfixed])
        data["Metadata"]["OS"]["Eosl"] = True
        (folder / "scan.json").write_text(json.dumps(data))
        body = self.render()
        self.assertIn("| base/go-builder | 1 | 1 | 1 / 1 | 📄 Report-only findings; OS EOL (report-only) |", body)
        self.assertIn("⛔ Blocking: 0 · ⏳ Tracked (no fix): 0 · 📄 Raw-base report-only: 2", body)
        self.assertIn("| base/go-builder | HIGH | 📄 report-only (raw base) |", body)

    def test_row_and_comment_limits(self):
        self.fixture(vulns=[self.vuln(f"CVE-2026-{1000 + i}") for i in range(200)])
        body = self.render()
        self.assertIn("Showing 150/200", body)
        self.assertIn("<details>", body)
        self.assertLessEqual(len(body), 55000)


if __name__ == "__main__":
    unittest.main()
