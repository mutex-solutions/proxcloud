#!/usr/bin/env python3
"""Fail-closed Trivy JSON/DB gate; stdlib only, two owner-approved, dated VEX entries.

Owner-approved PR209 policy for final shipped targets (lockfiles, product images,
controlled-base prototype, template outputs), classifying HIGH/CRITICAL only:
  blocking  non-empty FixedVersion; or no fix once UNFIXED_REVIEW_BY is reached.
  tracked   no FixedVersion: printed and counted, not blocking until
            UNFIXED_REVIEW_BY (UTC date); on/after it they block again.
  vex       an OWNER_VEX entry below, only while unexpired and every evidence
            condition matches; always printed, never silently dropped.
No other ignore, allowlist, suppression or severity change exists.

Exit 0: valid, fresh evidence and nothing blocking (tracked/vex may be present).
Exit 1: blocking findings or end-of-life image OS.
Exit 2: missing, malformed, stale, or unidentifiable scan evidence.
Raw upstream bases call this CLI too but treat exit 1 as report-only.
"""

import argparse
from collections import namedtuple
from datetime import date, datetime, timedelta, timezone
import json
from pathlib import Path
import re
import sys


# Owner decision 2026-11-12 (pr209-merge-policy): unfixed HIGH/CRITICAL are
# time-bounded tracking only. From this UTC date on they block to force re-review.
# Owner decision 2026-11-15, after the review in docs/security-unfixed-review.md:
# moved from 2026-12-12 to 2027-03-12. PIP_SBOM_VEX.expires below did not move.
UNFIXED_REVIEW_BY = date(2027, 3, 12)

OwnerVex = namedtuple("OwnerVex", "vulnerability package installed carrier carrier_version expires summary")
# VEX 1 of 2, approved by the owner for PR209 (2026-11-12). Evidence
# (pip263-vex-evidence.json): official wheel pip-26.3-py3-none-any.whl
# SHA256 f3b60b20ffaadd4415ed7957212a38ac63fa4c5fa375bd0f4a797777940fad13 ships
# pip/_vendor/bom.cdx.json SHA256
# 5c78ac0296d2e95805bdad6b8dfbdaa292eab2506bf0e519f4a4c1a6fc4310e8, a CycloneDX
# SBOM listing component pkg:pypi/setuptools@70.3.0. pip vendors only
# pkg_resources (LICENSE, __init__.py); the vulnerable setuptools/package_index.py
# (CVE-2025-47273 PackageIndex path traversal) is absent. Trivy reports that SBOM
# component as an installed package. It is matched only when (see _vex_applies):
#   - VulnerabilityID/PkgName/InstalledVersion are exactly the values below;
#   - the same Result's Packages entry with the vulnerability's
#     PkgIdentifier.UID is unique, AnalyzedBy "sbom", without FilePath, and the
#     vulnerability has no PkgPath;
#   - every FilePath-bearing "pip" in the report is 26.3, and one exists;
#   - no FilePath-bearing (physically installed) setuptools 70.3.0 exists.
# Layer identity is deliberately not used: Trivy may attribute SBOM components
# to other layers. On/after `expires` (UTC date) it no longer applies.
PIP_SBOM_VEX = OwnerVex(
    vulnerability="CVE-2025-47273", package="setuptools", installed="70.3.0",
    carrier="pip", carrier_version="26.3", expires=date(2026, 12, 31),
    summary="setuptools 70.3.0 listed only in pip 26.3 vendored SBOM "
            "(pip/_vendor/bom.cdx.json); vulnerable setuptools/package_index.py not shipped")

NpmTarVex = namedtuple("NpmTarVex", "vulnerabilities package installed purl pkg_paths targets expires summary")
# VEX 2 of 2, approved by the owner on 2026-12-02 (asked and answered), dated and
# tracked in https://github.com/mutex-solutions/proxcloud/issues/611 ("Bump npm when it
# bundles tar >= 8.0.2 and remove the tar VEX"). tar 7.5.22 is npm's own bundled copy;
# CVE-2026-140252 and the 17 tar advisories of 2026-12-02 are fixed only in tar 8.0.0
# (CVE-2026-140240: 8.0.2; CVE-2026-140242 also in 7.5.24, which npm does not bundle
# either), and no npm or Node.js release bundles tar 8 (npm 10.9.11, 11.21.2/11.21.3,
# 12.2.3 and Node 22-27 all bundle 7.5.22). CVE-2026-140230 and CVE-2026-140231 were
# approved by the owner on 2026-12-03 for the same reason: fixed only in tar 8.0.0, and
# npm latest still bundles ^7.5.22 (checked with npm view npm@latest dependencies.tar).
# npm is needed at run time in these images. Remove this entry when npm bundles
# tar >= 8.0.2, and no later than `expires`. It is matched only when (see
# _npm_tar_vex_applies):
#   - the caller names one of `targets` (--target) and the report is an identified
#     image (--expected-image-id); the portal images, the lockfiles and the raw bases
#     are never in `targets`;
#   - the Result is Class lang-pkgs, Type node-pkg;
#   - VulnerabilityID is one of `vulnerabilities`, PkgName/InstalledVersion are exactly
#     tar/7.5.22 and PkgIdentifier.PURL is exactly pkg:npm/tar@7.5.22;
#   - PkgPath is exactly npm's own tar (usr/local/lib/... from Node's own npm or the
#     npm@11.21.2 global install, usr/lib/... from NodeSource). A tar anywhere else,
#     including one nested deeper under npm, is not covered.
# On/after `expires` (UTC date) it no longer applies.
NPM_TAR_VEX = NpmTarVex(
    vulnerabilities=(
        "CVE-2026-140230", "CVE-2026-140231",
        "CVE-2026-140234", "CVE-2026-140235", "CVE-2026-140236", "CVE-2026-140237",
        "CVE-2026-140238", "CVE-2026-140239", "CVE-2026-140240", "CVE-2026-140241",
        "CVE-2026-140242", "CVE-2026-140244", "CVE-2026-140245", "CVE-2026-140246",
        "CVE-2026-140247", "CVE-2026-140248", "CVE-2026-140249", "CVE-2026-140250",
        "CVE-2026-140251", "CVE-2026-140252"),
    package="tar", installed="7.5.22", purl="pkg:npm/tar@7.5.22",
    pkg_paths=("usr/local/lib/node_modules/npm/node_modules/tar/package.json",
               "usr/lib/node_modules/npm/node_modules/tar/package.json"),
    targets=("controlled-base-prototype", "template/base", "template/mcp-gateway",
             "template/code-interpreter", "template/node", "template/codex", "template/opencode",
             "template/claude", "template/amp", "template/gemini"),
    expires=date(2026, 12, 31),
    summary="tar 7.5.22 only as npm's own bundled copy (node_modules/npm/node_modules/tar) in the "
            "template and controlled base images; no npm release bundles tar >= 8.0.2 yet (#611); "
            "approved by the owner on 2026-12-02 (CVE-2026-140230 and CVE-2026-140231 on 2026-12-03)")

OWNER_VEX = (PIP_SBOM_VEX, NPM_TAR_VEX)
# One label for the scan summaries; both entries expire the same day today.
VEX_EXPIRES = ", ".join(sorted({vex.expires.isoformat() for vex in OWNER_VEX}))

GateResult = namedtuple("GateResult", "blocking tracked vex eol")


class InvalidReport(ValueError):
    """Evidence is insufficient to claim a successful scan."""


def _object(value, label):
    if not isinstance(value, dict):
        raise InvalidReport(f"{label} must be an object")
    return value


def _text(value, label):
    if not isinstance(value, str) or not value.strip():
        raise InvalidReport(f"{label} must be a nonempty string")
    return value


def _unique_object(pairs):
    result = {}
    for key, value in pairs:
        if key in result:
            raise InvalidReport(f"duplicate JSON key: {key!r}")
        result[key] = value
    return result


def load_json(path):
    with Path(path).open(encoding="utf-8") as handle:
        return json.load(handle, object_pairs_hook=_unique_object)


def _now(now):
    now = now or datetime.now(timezone.utc)
    if now.tzinfo is None:
        raise ValueError("now must be timezone-aware")
    return now


def utc_today(now=None):
    return _now(now).astimezone(timezone.utc).date()


def validate_db(metadata, now=None):
    """Both publication and download must be within 24h; tolerate 5m skew."""
    metadata = _object(metadata, "database metadata")
    if type(metadata.get("Version")) is not int or metadata["Version"] != 2:
        raise InvalidReport("unsupported or missing database Version (expected 2)")
    now = _now(now)
    for key in ("UpdatedAt", "DownloadedAt"):
        raw = _text(metadata.get(key), f"database {key}")
        try:
            stamp = datetime.fromisoformat(raw.replace("Z", "+00:00"))
        except ValueError as exc:
            raise InvalidReport(f"invalid database {key} timestamp") from exc
        if stamp.tzinfo is None:
            raise InvalidReport(f"database {key} must include a timezone")
        age = now - stamp
        if age > timedelta(hours=24) or age < -timedelta(minutes=5):
            raise InvalidReport(f"database {key} is stale or in the future")
    return metadata


def _normalized(name):
    # PEP 503 normalization widens the report-wide exclusions (fail closed).
    return re.sub(r"[-_.]+", "-", name).lower() if isinstance(name, str) else None


def _vex_report_preconditions(results):
    """Report-wide VEX conditions; any unexpected package shape disables the VEX.

    Only an SBOM component (AnalyzedBy "sbom" and no FilePath key) is treated as
    not physically installed. Everything else, including FilePath-less OS
    packages, counts as installed: a stricter reading never widens the VEX.
    """
    installed_pips = 0
    for result in results:
        if not isinstance(result, dict):
            return False
        packages = result.get("Packages")
        if packages is None:
            continue
        if not isinstance(packages, list):
            return False
        for package in packages:
            if not isinstance(package, dict):
                return False
            if "FilePath" not in package and package.get("AnalyzedBy") == "sbom":
                continue
            name = _normalized(package.get("Name"))
            if name == PIP_SBOM_VEX.carrier:
                if package.get("Version") != PIP_SBOM_VEX.carrier_version:
                    return False
                path = package.get("FilePath")
                if isinstance(path, str) and path.strip():
                    installed_pips += 1
            elif name == PIP_SBOM_VEX.package and package.get("Version") == PIP_SBOM_VEX.installed:
                return False
    return installed_pips > 0


def _vex_applies(vulnerability, result, report_ok, today):
    if not report_ok or today >= PIP_SBOM_VEX.expires:
        return False
    if (vulnerability.get("VulnerabilityID"), vulnerability.get("PkgName"),
            vulnerability.get("InstalledVersion")) != (
            PIP_SBOM_VEX.vulnerability, PIP_SBOM_VEX.package, PIP_SBOM_VEX.installed):
        return False
    if "PkgPath" in vulnerability:
        return False
    identifier = vulnerability.get("PkgIdentifier")
    uid = identifier.get("UID") if isinstance(identifier, dict) else None
    packages = result.get("Packages")
    if not isinstance(uid, str) or not uid or not isinstance(packages, list):
        return False
    matches = [p for p in packages if isinstance(p, dict) and isinstance(p.get("Identifier"), dict)
               and p["Identifier"].get("UID") == uid]
    if len(matches) != 1:
        return False
    package = matches[0]
    return (package.get("AnalyzedBy") == "sbom" and "FilePath" not in package
            and package.get("Name") == PIP_SBOM_VEX.package
            and package.get("Version") == PIP_SBOM_VEX.installed)


def _npm_tar_vex_applies(vulnerability, result, target, today):
    # Tuples, not sets: membership never hashes untrusted report values.
    vex, identifier = NPM_TAR_VEX, vulnerability.get("PkgIdentifier")
    return (today < vex.expires and target in vex.targets
            and (result.get("Class"), result.get("Type")) == ("lang-pkgs", "node-pkg")
            and vulnerability.get("VulnerabilityID") in vex.vulnerabilities
            and vulnerability.get("PkgName") == vex.package
            and vulnerability.get("InstalledVersion") == vex.installed
            and isinstance(identifier, dict) and identifier.get("PURL") == vex.purl
            and vulnerability.get("PkgPath") in vex.pkg_paths)


def validate_report(report, expected_image_id=None, now=None, target=None):
    """Validate evidence before deciding severity; return a classified GateResult.

    `target` (e.g. "template/base") scopes NPM_TAR_VEX; it counts only for an
    identified image report.
    """
    today = utc_today(now)
    report = _object(report, "report")
    if type(report.get("SchemaVersion")) is not int or report["SchemaVersion"] != 2:
        raise InvalidReport("unsupported or missing report SchemaVersion")
    _text(report.get("ArtifactName"), "ArtifactName")
    artifact_type = _text(report.get("ArtifactType"), "ArtifactType")
    metadata = _object(report.get("Metadata"), "Metadata")
    eol = False
    if expected_image_id is not None:
        _text(expected_image_id, "expected image ID")
        if artifact_type != "container_image":
            raise InvalidReport("expected a container_image report")
        if metadata.get("ImageID") != expected_image_id:
            raise InvalidReport("report ImageID does not match the locally built image")
        os_info = _object(metadata.get("OS"), "image OS")
        _text(os_info.get("Family"), "image OS Family")
        _text(os_info.get("Name"), "image OS Name/version")
        if os_info["Family"].lower() == "unknown" or os_info["Name"].lower() == "unknown":
            raise InvalidReport("image OS coverage is unknown")
        if "Eosl" in os_info and type(os_info["Eosl"]) is not bool:
            raise InvalidReport("image OS Eosl must be boolean")
        # Trivy omits false Eosl in JSON; absence is not an unknown OS when
        # Family and Name are present. The scanner also uses --exit-on-eol 1.
        eol = os_info.get("Eosl", False)
    elif artifact_type not in {"filesystem", "repository"}:
        # Trivy identifies a git checkout scanned with `fs` as a repository.
        raise InvalidReport("expected a filesystem or repository report")
    results = report.get("Results")
    if not isinstance(results, list):
        raise InvalidReport("Results must be an array (empty is valid)")
    if expected_image_id is not None:
        # OS identity alone is not evidence that the package scanner ran.
        os_results = [r for r in results if isinstance(r, dict) and r.get("Class") == "os-pkgs"]
        if not os_results or not any(r.get("Type") == metadata["OS"]["Family"] for r in os_results):
            raise InvalidReport("missing OS-package result for the identified image OS")
    report_ok = _vex_report_preconditions(results)
    # The loop below reuses `target` for each Result's Target; keep the scan target apart.
    vex_target = target if expected_image_id is not None else None
    review_due = today >= UNFIXED_REVIEW_BY
    classified = {"blocking": [], "tracked": [], "vex": []}
    severities = {"UNKNOWN", "LOW", "MEDIUM", "HIGH", "CRITICAL"}
    for index, result in enumerate(results):
        result = _object(result, f"Results[{index}]")
        target = _text(result.get("Target"), "result Target")
        vulnerabilities = result.get("Vulnerabilities")
        if vulnerabilities is None:
            continue  # Trivy omits or nulls this field on clean targets.
        if not isinstance(vulnerabilities, list):
            raise InvalidReport("Vulnerabilities must be an array or null")
        for vulnerability in vulnerabilities:
            vulnerability = _object(vulnerability, "vulnerability")
            severity = vulnerability.get("Severity")
            if severity not in severities:
                raise InvalidReport("missing or invalid vulnerability Severity")
            identifier = _text(vulnerability.get("VulnerabilityID"), "VulnerabilityID")
            package = _text(vulnerability.get("PkgName"), "PkgName")
            installed = _text(vulnerability.get("InstalledVersion"), "InstalledVersion")
            fixed = vulnerability.get("FixedVersion", "")
            if not isinstance(fixed, str):
                raise InvalidReport("FixedVersion must be a string when present")
            if severity not in {"HIGH", "CRITICAL"}:
                continue
            vex = (PIP_SBOM_VEX if _vex_applies(vulnerability, result, report_ok, today) else
                   NPM_TAR_VEX if _npm_tar_vex_applies(vulnerability, result, vex_target, today) else None)
            if vex:
                kind = "vex"
                reason = f"owner-approved VEX (expires {vex.expires.isoformat()}): {vex.summary}"
            elif fixed:
                kind, reason = "blocking", "fixed version available"
            elif review_due:
                kind = "blocking"
                reason = f"no fixed version; re-review deadline {UNFIXED_REVIEW_BY.isoformat()} reached"
            else:
                kind = "tracked"
                reason = f"no fixed version; tracked, non-blocking until {UNFIXED_REVIEW_BY.isoformat()}"
            url = vulnerability.get("PrimaryURL")
            classified[kind].append({
                "class": kind, "reason": reason, "target": target, "severity": severity,
                "id": identifier, "package": package, "installed": installed,
                "fixed": fixed, "url": url if isinstance(url, str) else ""})
    return GateResult(classified["blocking"], classified["tracked"], classified["vex"], eol)


def main(argv=None, now=None):
    parser = argparse.ArgumentParser(description=__doc__,
                                     formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("report", nargs="?", help="Trivy JSON report; omit for DB-only check")
    parser.add_argument("--db-metadata", required=True)
    parser.add_argument("--expected-image-id")
    parser.add_argument("--target", help="scan target name, e.g. template/base; scopes NPM_TAR_VEX")
    args = parser.parse_args(argv)
    try:
        now = _now(now)
        validate_db(load_json(args.db_metadata), now)
        if args.report is None:
            if args.expected_image_id is not None:
                raise InvalidReport("--expected-image-id requires a report")
            print("Database publication and download timestamps are fresh.")
            return 0
        gate = validate_report(load_json(args.report), args.expected_image_id, now, args.target)
        for finding in (*gate.blocking, *gate.vex, *gate.tracked):
            # JSON escaping keeps arbitrary package/target strings from becoming
            # workflow commands or injecting additional log lines.
            line = {k: v for k, v in finding.items() if k != "url"}
            print(json.dumps(dict(line, fixed=line["fixed"] or "NO FIX AVAILABLE"), sort_keys=True))
        print(f"Blocking HIGH/CRITICAL: {len(gate.blocking)}; "
              f"tracked without fix (non-blocking until {UNFIXED_REVIEW_BY.isoformat()}): {len(gate.tracked)}; "
              f"owner-approved VEX (expires {VEX_EXPIRES}): {len(gate.vex)}; "
              f"image OS EOL: {gate.eol}")
        return 1 if gate.blocking or gate.eol else 0
    except Exception as exc:  # noqa: BLE001 - any crash is invalid evidence (exit 2), never "findings" (1)
        print("Invalid scan evidence: " + json.dumps(f"{type(exc).__name__}: {exc}"[:2000]), file=sys.stderr)
        return 2


if __name__ == "__main__":
    try:
        sys.exit(main())
    except SystemExit:
        raise
    except BaseException:  # noqa: BLE001 - interpreter-level failure is never a findings result
        sys.exit(2)
