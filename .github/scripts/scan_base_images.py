#!/usr/bin/env python3
"""Fixed PR209 upstream-base registry/blob scans, never image execution/build/push.

Hosted CI only. Owner decision (raw-base-gate-scope): these raw upstream/
builder/donor/site-package images (TARGETS) are REPORT-ONLY. Every one must still be completely scanned
with a fresh DB and valid evidence; their HIGH/CRITICAL findings and EOL never
fail this job. Exit 0: all completely scanned (findings, if any, reported);
2: any scan missing, stale, invalid or incomplete. Exit 1 is never returned.
Per-target status.txt: 0 nothing the final-image gate would block, 1 valid
evidence with report-only findings/EOL, 2 incomplete.
Raw upstream findings are not proof of packages shipped by an upgraded final image.
GPU/CUDA and old published template pins are deliberately outside this allowlist.
"""

import json
import os
from pathlib import Path
import re
import subprocess
import sys
import time


# Source-owned allowlist, transcribed from the PR209 remaining-base inventory.
# Never load refs, target paths or commands from a downloaded/user-supplied JSON.
# The last two entries are the pinned engine images of the standalone site package (docs/ironic-packaging.md,
# "Inputs and provenance"): the chart and the Compose file pin them by digest, and the pin must keep naming the
# same linux/amd64 image. Their digest is the provenance record; nothing copies the image anywhere.
TARGETS = (
    ("go-builder", "docker.io/library/golang:1.27.5-alpine", "builder", ("deploy/Dockerfile:6", "deploy/sandbox-proxy.Dockerfile:5", "deploy/sandbox-import.Dockerfile:4", "deploy/function-fetch.Dockerfile:2", "deploy/sandbox-runtime.Dockerfile:6,16", "deploy/templates/mcp-gateway/Dockerfile:9")),
    ("web-builder", "docker.io/library/node:24.22.2-alpine", "builder", ("web/Dockerfile:2; APP=client|admin",)),
    ("web-runtime", "docker.io/library/nginx:1.30.9-alpine", "upstream runtime", ("web/Dockerfile:10; APP=client|admin",)),
    ("alpine-runtime-donor", "docker.io/library/alpine:3.24.4", "upstream runtime/donor", ("deploy/Dockerfile:40", "deploy/sandbox-runtime.Dockerfile:29")),
    ("proxy-distroless", "gcr.io/distroless/static-debian12:nonroot", "upstream runtime", ("deploy/sandbox-proxy.Dockerfile:15",)),
    ("import-distroless", "gcr.io/distroless/static:nonroot", "upstream runtime", ("deploy/sandbox-import.Dockerfile:13", "deploy/function-fetch.Dockerfile:8")),
    ("template-e2b-base", "docker.io/e2bdev/base@sha256:8aebbf5e7d1209ebdc4bbc5999624556c2d9eebe91b9fded756ff2d688367065", "upstream runtime", ("deploy/templates/base/Dockerfile:3",)),
    ("template-cpu-python", "docker.io/library/python@sha256:bcaf104ef2827b827bdd0b8b351742783fc050296e1dc150113e6ec869e652d0", "upstream runtime", ("deploy/templates/code-interpreter/Dockerfile:6-7; CPU default", "deploy/templates/build.sh:67")),
    ("template-node", "docker.io/library/node@sha256:6b9d4ea31e614e29f364bf75758458731eb1e105b80c99667438dd6b3fe262e0", "upstream runtime", ("deploy/templates/node/Dockerfile:2",)),
    ("template-desktop-ubuntu", "docker.io/library/ubuntu@sha256:8a2321a92b438238f93b4346fff61bc4259c99fdd4d9b52ee86f153fee0c344f", "upstream runtime", ("deploy/templates/desktop/Dockerfile:5",)),
    ("template-playwright-python", "mcr.microsoft.com/playwright/python@sha256:7d030ac0638b279ecc72493f8b6706fecef80a893679a23b02f912905c4915c0", "upstream runtime", ("deploy/templates/browser/Dockerfile:4",)),
    ("dsh-node-donor", "docker.io/library/node:24-bookworm-slim@sha256:57701ab7c5e907b8a28c043c4ae5dad66156fc2016bc05602f07d688cf2c0202", "binary donor (not shipped donor OS)", ("deploy/templates/dsh/Dockerfile node24; /opt/dsh/node/bin/node",)),
    ("mcp-node-donor", "docker.io/library/node:22-bookworm-slim@sha256:47725aca53d3295ec2d3be8f62726599b3033cc262edc2c7e429909b3ac599fc", "binary/npm donor (not shipped donor OS)", ("deploy/templates/base/Dockerfile node-toolchain; canonical node/npm", "deploy/templates/mcp-gateway/Dockerfile node; /opt/mcp/node/bin/node")),
    ("external-python", "docker.io/library/python:3.12-slim@sha256:c0f2c86bffc717a7b42cb53ff6022ff5f51f25f355ef496fca4b06b316e78fcd", "external runtime (not PR rebuild)", ("deploy/templates/images.yaml:9",)),
    ("metal3-ironic", "quay.io/metal3-io/ironic@sha256:388c1420dcde9b7bbcb1a7ec8ce8803720becf125cc8db4b160ba9bfca67fbb6", "standalone site package engine, pinned upstream build", ("deploy/charts/proxcloud-ironic/templates/_helpers.tpl; deploy/compose/compose.ironic.yaml:5",)),
    ("package-mariadb", "docker.io/library/mariadb@sha256:2b25eed044d8a905fc485627cd479a424b44561ae5f5a39b63cc3e89edbb20d8", "standalone site package database", ("deploy/charts/proxcloud-ironic/templates/database.yaml:25; deploy/compose/compose.ironic.yaml:41",)),
)
# Trivy 0.76.2 names the OS of this image (CentOS Stream 9) but does not read its RPM packages: only the language
# packages are scanned, and their list is the evidence. render_security_comment.py has the same entry.
LANG_ONLY_OS = {"metal3-ironic": "centos-stream"}
BUDGET = 5100
INDEX_TYPES = {"application/vnd.oci.image.index.v1+json", "application/vnd.docker.distribution.manifest.list.v2+json"}
IMAGE_TYPES = {"application/vnd.oci.image.manifest.v1+json", "application/vnd.docker.distribution.manifest.v2+json"}


def digest(value):
    if not isinstance(value, str) or not re.fullmatch(r"sha256:[0-9a-f]{64}", value):
        raise ValueError("missing or invalid sha256 digest")
    return value


def repository(ref):
    base = ref.split("@", 1)[0]
    # A registry port is not an image tag.
    return base.rsplit(":", 1)[0] if base.rfind(":") > base.rfind("/") else base


def unique_object(pairs):
    result = {}
    for key, value in pairs:
        if key in result:
            raise ValueError("duplicate JSON key")
        result[key] = value
    return result


GATE_SUMMARY = re.compile(r"Blocking HIGH/CRITICAL: [0-9]+; tracked without fix .*; image OS EOL: (?:True|False)")


def gate_summary_complete(path):
    """True only if the gate printed its final summary as the last line (it finished validation)."""
    try:
        with Path(path).open("rb") as handle:
            handle.seek(0, os.SEEK_END)
            size = handle.tell()
            handle.seek(max(0, size - 65536))
            tail = handle.read().decode("utf-8", "replace").rstrip("\n").splitlines()
    except OSError:
        return False
    return bool(tail) and GATE_SUMMARY.fullmatch(tail[-1]) is not None


def run_command(argv, deadline, timeout, **kwargs):
    remaining = deadline - time.monotonic() - 5
    if remaining <= 0:
        raise TimeoutError("base scan wall-clock budget exhausted")
    return subprocess.run(argv, timeout=min(timeout, remaining), check=False, **kwargs)


def inspect_json(ref, option, deadline):
    argv = ["docker", "buildx", "imagetools", "inspect", ref, *option]
    result = run_command(argv, deadline, 60, capture_output=True, text=True)
    if result.returncode or not result.stdout or len(result.stdout) > 8 * 1024 * 1024:
        raise ValueError("registry metadata inspection failed or exceeded byte budget")
    value = json.loads(result.stdout, object_pairs_hook=unique_object)
    if not isinstance(value, dict):
        raise ValueError("registry metadata must be an object")
    return value


def select_manifest(index):
    manifests = index.get("manifests")
    if not isinstance(manifests, list) or not manifests or len(manifests) > 256:
        raise ValueError("missing or oversized platform manifest list")
    candidates = []
    for entry in manifests:
        if not isinstance(entry, dict) or not isinstance(entry.get("platform"), dict):
            raise ValueError("invalid platform descriptor")
        platform = entry["platform"]
        if (platform.get("os") == "linux" and platform.get("architecture") == "amd64"
                and platform.get("variant", "") in ("", "v1")):
            if entry.get("mediaType") not in IMAGE_TYPES:
                raise ValueError("selected descriptor is not an image manifest")
            candidates.append(digest(entry.get("digest")))
    if len(candidates) != 1:
        raise ValueError("expected exactly one linux/amd64 image, excluding attestations")
    return candidates[0]


def resolve_image(ref, deadline):
    # Resolve once, then only inspect immutable refs: no mutable-tag scan race.
    descriptor = inspect_json(ref, ["--format", "{{json .Manifest}}"], deadline)
    source_digest = digest(descriptor.get("digest"))
    if "@" in ref and digest(ref.split("@", 1)[1]) != source_digest:
        raise ValueError("registry descriptor differs from source pin")
    repo = repository(ref)
    source_manifest = inspect_json(repo + "@" + source_digest, ["--raw"], deadline)
    media_type = source_manifest.get("mediaType")
    index_digest = None
    if media_type in INDEX_TYPES:
        index_digest = source_digest
        platform_digest = select_manifest(source_manifest)
        manifest = inspect_json(repo + "@" + platform_digest, ["--raw"], deadline)
    elif media_type in IMAGE_TYPES:
        platform_digest = source_digest
        manifest = source_manifest
        # A single manifest has no platform field; inspect its immutable config.
        # Unsupported CLI shapes fail closed, never guess the host platform.
        config = inspect_json(repo + "@" + platform_digest,
                              ["--format", "{{json .Image}}"], deadline)
        if (config.get("os") != "linux" or config.get("architecture") != "amd64"
                or config.get("variant", "") not in ("", "v1")):
            raise ValueError("single manifest config is not linux/amd64")
    else:
        raise ValueError("unsupported registry manifest media type")
    if manifest.get("mediaType") not in IMAGE_TYPES or not isinstance(manifest.get("config"), dict):
        raise ValueError("selected manifest lacks image config")
    config_digest = digest(manifest["config"].get("digest"))
    return {"ref": ref, "source_digest": source_digest, "index_digest": index_digest,
            "platform_manifest_digest": platform_digest, "config_digest": config_digest,
            "immutable_ref": repo + "@" + platform_digest, "platform": "linux/amd64"}


def trivy_command(trivy, output, immutable_ref):
    """The Trivy call of every registry scan (bom_upstream.py uses it too): remote blobs only, nothing is run."""
    return [str(Path(trivy).resolve()), "image", "--config", "",
            "--ignorefile", "", "--disable-telemetry", "--skip-version-check",
            "--ignore-unfixed=false", "--exit-on-eol", "1", "--image-src", "remote",
            "--platform", "linux/amd64", "--scanners", "vuln", "--skip-db-update",
            "--list-all-pkgs", "--severity", "HIGH,CRITICAL", "--exit-code", "0",
            "--format", "json", "--output", str(output), immutable_ref]


def scan_image(root, target_spec, sha, deadline):
    # Only tuples from our constant allowlist can name directories/registry inputs.
    if target_spec not in TARGETS:
        raise ValueError("target is not in the source allowlist")
    name, ref, role, scopes = target_spec
    target = root / "result" / "bases" / name
    target.mkdir(parents=True, exist_ok=False)
    provenance = {"targetid": name, "ref": ref, "role": role, "scopes": scopes,
                  "source_sha": sha, "coverage": "upstream registry blobs; no image execution"}
    status = 2
    try:
        provenance.update(resolve_image(ref, deadline))
        (target / "source.json").write_text(json.dumps(provenance, indent=2) + "\n", encoding="utf-8")
        (target / "image-id.txt").write_text(provenance["config_digest"] + "\n", encoding="utf-8")
        with (target / "trivy.log").open("w", encoding="utf-8") as log:
            scanned = run_command(trivy_command(root / "tools/trivy", target / "scan.json", provenance["immutable_ref"]),
                                  deadline, 600, stdout=log, stderr=subprocess.STDOUT)
        with (target / "gate.txt").open("w", encoding="utf-8") as log:
            gated = run_command([
                sys.executable, str(root / ".github/scripts/check_scan_report.py"),
                "--db-metadata", str(root / "result/db-metadata.json"),
                "--expected-image-id", provenance["config_digest"],
                *(["--lang-only-os", LANG_ONLY_OS[name]] if name in LANG_ONLY_OS else []), str(target / "scan.json"),
            ], deadline, 30, stdout=log, stderr=subprocess.STDOUT)
        # Gate exit 1 (findings/EOL) is still recorded per target, as report-only;
        # gate exit 2 or an unexplained scanner error remains incomplete evidence.
        # Report-only makes exit 1 non-failing, so accept it only when the gate
        # actually completed validation and printed its final summary line.
        status = gated.returncode if gated.returncode in (0, 1) else 2
        if status in (0, 1) and not gate_summary_complete(target / "gate.txt"):
            status = 2
        if scanned.returncode and not (scanned.returncode == 1 and status == 1):
            status = 2
    except (OSError, ValueError, TypeError, TimeoutError, subprocess.TimeoutExpired) as exc:
        with (target / "gate.txt").open("a", encoding="utf-8") as log:
            log.write("Incomplete scan: " + json.dumps(str(exc)) + "\n")
    (target / "source.json").write_text(json.dumps(provenance, indent=2) + "\n", encoding="utf-8")
    (target / "status.txt").write_text(str(status) + "\n", encoding="utf-8")
    print(f"Base {name}: status {status}" + (" (report-only findings/EOL)" if status == 1 else ""), flush=True)
    return status


def main():
    sha = os.environ.get("SOURCE_SHA", "")
    if not re.fullmatch(r"[0-9a-f]{40}", sha):
        print("SOURCE_SHA must be a lowercase 40-character commit SHA", file=sys.stderr)
        return 2
    root = Path.cwd().resolve()
    (root / "result").mkdir(exist_ok=True)
    deadline = time.monotonic() + BUDGET
    statuses, errors = {}, []
    for spec in TARGETS:
        try:
            statuses[spec[0]] = scan_image(root, spec, sha, deadline)
        except (OSError, ValueError) as exc:
            errors.append({"targetid": spec[0], "error": str(exc)})
    missing = sorted({spec[0] for spec in TARGETS} - statuses.keys())
    # Report-only: findings/EOL (status 1) never fail; incomplete evidence does.
    final = 2 if errors or missing or 2 in statuses.values() else 0
    summary = {"status": final, "source_sha": sha, "targets": statuses,
               "missing": missing, "errors": errors, "deferred": ["gpu-pytorch-cuda"],
               "report_only_findings": sorted(n for n, s in statuses.items() if s == 1),
               "policy": "report-only: raw base findings/EOL never fail; missing, stale, invalid or incomplete scans fail",
               "attribution": "Raw upstream bases, not proof of final installed package versions."}
    (root / "result/base-status.json").write_text(json.dumps(summary, indent=2) + "\n", encoding="utf-8")
    print(json.dumps(summary, sort_keys=True), flush=True)
    return final


if __name__ == "__main__":
    sys.exit(main())
