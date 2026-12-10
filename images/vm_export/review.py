"""Derive the per-run Kubernetes k8s-review.json from a gated inventory and a committed reviewed baseline.

    cd images && python3 -m vm_export.review derive --inventory inventory.json --inventory-run inventory-run.json \
        --copy-receipt copy-receipt.json --baseline vm_export/baselines/ubuntu-2604-k8s.json \
        --kubernetes-version 1.37.2 --out k8s-review.json
    cd images && python3 -m vm_export.review project --inventory inventory.json   # baseline "inventory" draft

The inventory must equal the baseline's reviewed facts EXCEPT the allowlisted version fields:
kubeadm/kubelet/kubectl == the requested K8S_VERSIONS member (deb revision -1.1), kubernetes-cni
from the baseline's explicit allowlist, and the source disk size (facts.parent raw_bytes ==
virtual_bytes, a member of vm_sanitize.VIRTUAL_BYTES["kubernetes"]; the baseline records its own
20 GiB). Any other difference refuses with the differing field paths
only (never values or guest-chosen names). package_policy_sha256 = sha256 of the compact sorted JSON of
the package policy. The source sha256 and the stopped-template fact come from the evidence chain only:
the inventory bytes must be the ones its clean, accepted inventory run recorded, and that run's source
pin must be the raw of a guarded copy receipt (template stopped and unchanged before == after).

A native CachyOS export has a baseline too (vm_export/baselines/cachyos.json, read by vm_export.pipeline's review
stage, see os_review): reviewed minimum package versions and the vendor's cloud-init drop-ins.
"""
import argparse
import copy
import hashlib
import json
from pathlib import Path
import re
import sys

from vm_sanitize import K8S_DEB_RELEASE, K8S_VERSIONS, PACMAN_VERSION, VIRTUAL_BYTES

K8S_PACKAGES = ("kubeadm", "kubelet", "kubectl")
# Inventory paths that may differ between reviewed builds; each is checked separately below.
VERSION_FIELDS = (("facts", "k8s", "version"), ("facts", "k8s", "kubernetes_packages"),
                  *(("packages", name) for name in K8S_PACKAGES + ("kubernetes-cni",)))
# The source disk size: the baseline records its own template's (20 GiB); an inventory may carry any allowlisted one.
SIZE_FIELDS = (("facts", "parent", "raw_bytes"), ("facts", "parent", "virtual_bytes"))
BASELINE_KEYS = {"kind", "os", "basis", "kubernetes_cni_versions", "review", "package_policy", "inventory"}
REVIEW_KEYS = {"bios", "cloud_base_config_reviewed", "cloud_default_user", "kubelet_active", "network_backend",
               "retained_package_policy_reviewed", "runtime_version", "reviewed_dropins", "sudoers_sha256",
               "sudoers_readme_sha256"}
POLICY_KEYS = {"containerd", "runc", "image_builder"}
# Maps keyed by guest-chosen strings (drop-in file names, account names): a refusal names the map only.
GUEST_KEYED = {"dropin_default_users", "shadow_marker_classes"}


class ReviewRefused(ValueError):
    def __init__(self, fields):
        self.fields = sorted(fields)
        super().__init__("review refused: " + ", ".join(self.fields))


def compact(obj):
    return json.dumps(obj, sort_keys=True, separators=(",", ":"))


def project(inventory, fields=VERSION_FIELDS):
    """The inventory without the allowlisted version fields."""
    out = copy.deepcopy(inventory)
    for path in fields:
        node = out
        for key in path[:-1]:
            node = node.get(key, {}) if type(node) is dict else {}
        if type(node) is dict:
            node.pop(path[-1], None)
    return out


def diff(a, b, path=""):
    """Field paths where a and b differ (dict keys recursively, lists/scalars compared whole)."""
    if type(a) is dict and type(b) is dict and path not in GUEST_KEYED:
        found = []
        for key in sorted(set(a) | set(b)):
            sub = path + "." + key if path else key
            found += [sub] if (key in a) != (key in b) else diff(a[key], b[key], sub)
        return found
    return [] if (type(a), compact(a)) == (type(b), compact(b)) else [path or "<root>"]  # Type-strict, lists too.


def package_policy(inventory, baseline):
    packages = inventory["packages"]
    return {"kubernetes_packages": {name: packages[name] for name in K8S_PACKAGES + ("kubernetes-cni",)},
            "held": sorted(name for name, word in inventory["package_status_word"].items() if word == "hold"),
            "containerd": baseline["package_policy"]["containerd"], "runc": baseline["package_policy"]["runc"],
            "containerd_config_sha256": inventory["runtime"]["containerd_config_sha256"],
            "containerd_enabled": inventory["runtime"]["containerd_unit_enabled"],
            "crictl_present": inventory["runtime"]["crictl_present"],
            "image_builder": baseline["package_policy"]["image_builder"]}


def bind(inventory_bytes, inventory_run, receipt):
    """The source sha256 the inventory was taken from, proven by the run record and the copy receipt."""
    try:
        ok = (inventory_run["clean"] is True and inventory_run["accepted"] is True
              and inventory_run["stop_reason"] is None and inventory_run["cleanup_errors"] == []
              and inventory_run["cgroup_empty_or_absent"] is True
              and inventory_run["inventory_sha256"] == hashlib.sha256(inventory_bytes).hexdigest())
        sha = inventory_run["pins"]["/input/source.raw"]
        bound = (receipt["kind"] == "TemplateDiskCopy" and receipt["template_unchanged_stopped"] is True
                 and receipt["raw_sha256"] == sha)
    except (KeyError, TypeError):
        raise ReviewRefused(["evidence"]) from None
    refused = ([] if ok else ["inventory_run"]) + ([] if bound else ["copy_receipt"])
    if refused:
        raise ReviewRefused(refused)
    return sha


def derive(inventory, baseline, k8s_version, source_raw_sha256):
    """Pure diff against the baseline; source_raw_sha256 must come from bind()."""
    if not (type(baseline) is dict and set(baseline) == BASELINE_KEYS and baseline["kind"] == "K8sReviewBaseline"
            and set(baseline["review"]) == REVIEW_KEYS and set(baseline["package_policy"]) == POLICY_KEYS):
        raise ReviewRefused(["baseline"])
    refused = []
    if k8s_version not in K8S_VERSIONS:
        refused.append("kubernetes_version")
    if re.fullmatch(r"[0-9a-f]{64}", str(source_raw_sha256)) is None:
        refused.append("source_raw_sha256")
    if type(inventory) is not dict or inventory.get("policy_result") != "PASS_WITH_PLACEHOLDER_REVIEW":
        raise ReviewRefused(refused + ["policy_result"])
    try:
        k8s = inventory["facts"]["k8s"]
        if k8s["version"] != k8s_version:
            refused.append("facts.k8s.version")
        if k8s["kubernetes_packages"] != {name: k8s_version for name in K8S_PACKAGES}:
            refused.append("facts.k8s.kubernetes_packages")
        packages = inventory["packages"]
        refused += ["packages." + name for name in K8S_PACKAGES
                    if packages.get(name) != k8s_version + "-" + K8S_DEB_RELEASE]
        if packages.get("kubernetes-cni") not in baseline["kubernetes_cni_versions"]:
            refused.append("packages.kubernetes-cni")
        parent = inventory["facts"]["parent"]
        if not (type(parent["virtual_bytes"]) is int and parent["virtual_bytes"] in VIRTUAL_BYTES["kubernetes"]
                and type(parent["raw_bytes"]) is int and parent["raw_bytes"] == parent["virtual_bytes"]):
            refused.append("facts.parent.virtual_bytes")
    except (KeyError, TypeError):
        raise ReviewRefused(refused + ["inventory"]) from None
    refused += diff(project(baseline["inventory"], SIZE_FIELDS), project(project(inventory), SIZE_FIELDS))
    # The reviewed decisions must cover exactly the observed drop-ins and sudo bytes (baseline self-consistency).
    reviewed = baseline["review"]
    if ({(n, d) for n, d, _ in reviewed["reviewed_dropins"]} !=
            {(d["name"], d["sha256"]) for d in inventory["facts"]["cloud_dropins"]}):
        refused.append("review.reviewed_dropins")
    if inventory["sudoers"] != {k: reviewed[k] for k in ("sudoers_sha256", "sudoers_readme_sha256")}:
        refused.append("review.sudoers")
    if refused:
        raise ReviewRefused(refused)
    policy = package_policy(inventory, baseline)
    review = dict(baseline["review"], kubernetes_version=k8s_version, source_raw_sha256=source_raw_sha256,
                  source_hash_verified=True, source_stopped=True,
                  package_policy_sha256=hashlib.sha256(compact(policy).encode()).hexdigest())
    return review, policy


# A native OS baseline (CachyOS): what os_review compares the inventory with.
OS_BASELINE_KEYS = {"kind", "os", "basis", "minimum_versions", "cloud_dropins"}
VERSION = PACMAN_VERSION


def rpmvercmp(a, b):
    """libalpm's rpmvercmp on one version part: -1, 0 or 1 (ASCII; the callers check the characters)."""
    if a == b:
        return 0
    i = j = 0
    while i < len(a) and j < len(b):
        si, sj = i, j
        while i < len(a) and not a[i].isalnum():
            i += 1
        while j < len(b) and not b[j].isalnum():
            j += 1
        if i == len(a) or j == len(b):
            break
        if i - si != j - sj:  # Separators of different lengths.
            return -1 if i - si < j - sj else 1
        kind = str.isdigit if a[i].isdigit() else str.isalpha
        ei, ej = i, j
        while ei < len(a) and kind(a[ei]):
            ei += 1
        while ej < len(b) and kind(b[ej]):
            ej += 1
        x, y = a[i:ei], b[j:ej]
        if not y:  # A number is newer than letters.
            return 1 if kind is str.isdigit else -1
        if kind is str.isdigit:
            x, y = x.lstrip("0"), y.lstrip("0")
            if len(x) != len(y):
                return 1 if len(x) > len(y) else -1
        if x != y:
            return 1 if x > y else -1
        i, j = ei, ej
    if i >= len(a) and j >= len(b):
        return 0
    # Letters left over never beat an end: 1.0a < 1.0, and 1.0 < 1.0.1.
    return -1 if (i >= len(a) and not b[j].isalpha()) or (i < len(a) and a[i].isalpha()) else 1


def vercmp(a, b):
    """pacman's vercmp of two [epoch:]pkgver[-pkgrel]: the release counts only when both have one."""
    def evr(v):
        digits = len(v) - len(v.lstrip("0123456789"))
        epoch, v = (v[:digits] or "0", v[digits + 1:]) if v[digits:digits + 1] == ":" else ("0", v)
        version, dash, release = v.rpartition("-")
        return (epoch, version, release) if dash else (epoch, v, None)
    if a == b:
        return 0
    (e1, v1, r1), (e2, v2, r2) = evr(a), evr(b)
    return rpmvercmp(e1, e2) or rpmvercmp(v1, v2) or (rpmvercmp(r1, r2) if r1 is not None and r2 is not None else 0)


def os_review(inventory, baseline, os_name):
    """A CachyOS inventory against its baseline. A rolling release moves between two builds, so a package is held to
    a floor, not to one version: every package the baseline names is installed at its reviewed version or a newer
    one (pacman's order). The vendor's cloud-init drop-ins the sanitizer keeps must have the reviewed bytes; any
    other drop-in is removed by the sanitizer. Refusals name fields, never values."""
    if not (type(baseline) is dict and set(baseline) == OS_BASELINE_KEYS and baseline["kind"] == "OSReviewBaseline"
            and type(baseline["os"]) is list and os_name in baseline["os"]
            and type(baseline["minimum_versions"]) is dict and type(baseline["cloud_dropins"]) is dict
            and all(type(v) is str and VERSION.fullmatch(v) for v in baseline["minimum_versions"].values())):
        raise ReviewRefused(["baseline"])
    try:
        installed = inventory["pacman"]["packages"]
        refused = ["pacman.packages." + name for name, floor in sorted(baseline["minimum_versions"].items())
                   if type(installed.get(name)) is not str or VERSION.fullmatch(installed[name]) is None
                   or vercmp(installed[name], floor) < 0]
        kept = {row["name"]: row["sha256"] for row in inventory["cloud_dropins"]
                if row["name"] in baseline["cloud_dropins"]}
    except (KeyError, TypeError, AttributeError):
        raise ReviewRefused(["inventory"]) from None
    if kept != baseline["cloud_dropins"]:
        refused.append("cloud_dropins")
    if refused:
        raise ReviewRefused(refused)


def load(path):
    def unique(pairs):
        if len(dict(pairs)) != len(pairs):
            raise ValueError("duplicate key")
        return dict(pairs)
    return json.loads(Path(path).read_bytes().decode("ascii"), object_pairs_hook=unique)


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = parser.add_subparsers(dest="command", required=True)
    d = sub.add_parser("derive")
    d.add_argument("--baseline", required=True)
    d.add_argument("--kubernetes-version", required=True)
    d.add_argument("--inventory-run", required=True)
    d.add_argument("--copy-receipt", required=True)
    d.add_argument("--out", required=True)
    p = sub.add_parser("project")
    for s in (d, p):
        s.add_argument("--inventory", required=True)
    a = parser.parse_args(argv)
    try:
        inventory = load(a.inventory)
        if a.command == "project":
            print(json.dumps(project(inventory), indent=1, sort_keys=True))
            return 0
        sha = bind(Path(a.inventory).read_bytes(), load(a.inventory_run), load(a.copy_receipt))
        review, policy = derive(inventory, load(a.baseline), a.kubernetes_version, sha)
        with open(a.out, "x", encoding="ascii") as f:
            f.write(compact(review))  # Exactly the bytes the sanitizer capsule reads; no trailing newline.
        print(json.dumps({"package_policy": policy, "package_policy_sha256": review["package_policy_sha256"]},
                         sort_keys=True))
        return 0
    except ReviewRefused as exc:
        print(str(exc), file=sys.stderr)
        return 1
    except (OSError, ValueError, UnicodeError) as exc:
        print("review refused: unreadable input (" + type(exc).__name__ + ")", file=sys.stderr)
        return 2


if __name__ == "__main__":
    sys.exit(main())
