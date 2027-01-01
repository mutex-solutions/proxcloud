#!/usr/bin/env python3
"""bom_upstream.py on this repository's own pins and against recorded answers of the registries: no network, no Helm, no
Trivy, standard library only."""
import contextlib
from datetime import date, datetime, timedelta, timezone
import email.message
import hashlib
import importlib.util
import io
import json
from pathlib import Path
import re
import subprocess
import tarfile
import tempfile
import unittest
from unittest import mock
import urllib.error

ROOT = Path(__file__).resolve().parents[3]
spec = importlib.util.spec_from_file_location("bom_upstream", ROOT / ".github/scripts/bom_upstream.py")
bu = importlib.util.module_from_spec(spec)
spec.loader.exec_module(bu)
bu.time.sleep = bu.bv.time.sleep = lambda _: None  # retries without the wait
ROWS = bu.rows_for((ROOT / bu.BOM).read_text(encoding="utf-8"))

NOW = datetime(2026, 12, 25, 5, 0, tzinfo=timezone.utc)
TODAY = NOW.date()
A, B = ("sha256:" + c * 64 for c in "ab")


def sha(body):
    return "sha256:" + hashlib.sha256(body).hexdigest()


class Response(io.BytesIO):
    def __init__(self, body=b"", headers=None, status=200):
        super().__init__(body)
        self.status, self.headers = status, headers or {}


class Web:
    """urls: address -> body, or (body, headers). An address in `locked` answers 401 until a token comes."""

    def __init__(self, urls=(), locked=()):
        self.urls, self.locked, self.calls, self.tokens = dict(urls), locked, [], []

    def __call__(self, request, timeout=None):
        url = request.full_url
        self.calls.append((request.get_method(), url))
        self.tokens.append(request.get_header("Authorization"))
        if url.startswith("https://token.test/"):
            return Response(b'{"token": "anon"}')
        if url in self.locked and not request.get_header("Authorization"):
            raise self.error(url, 401, {"WWW-Authenticate": 'Bearer realm="https://token.test/t",service="s",scope="pull"'})
        if url not in self.urls:
            raise self.error(url, 404)
        answer = self.urls[url]
        body, headers = answer if isinstance(answer, tuple) else (answer, {})
        return Response(b"" if request.get_method() == "HEAD" else body, {"Docker-Content-Digest": sha(body), **headers})

    @staticmethod
    def error(url, code, headers=None):
        message = email.message.Message()
        for name, value in (headers or {}).items():
            message[name] = value
        return urllib.error.HTTPError(url, code, "", message, io.BytesIO())


def github(repo, *releases, page=1):
    """One recorded page of GitHub's releases: (tag, published_at[, "pre" | "draft"])."""
    return {"https://api.github.com/repos/%s/releases?per_page=100&page=%d" % (repo, page): json.dumps(
        [{"tag_name": r[0], "published_at": r[1], "prerelease": "pre" in r, "draft": "draft" in r} for r in releases]).encode()}


def oci_image(host, path, tag, created="2026-12-01T00:00:00Z"):
    """The answers for one image as registries give them: index, linux/amd64 manifest, configuration. Also its digests."""
    config = json.dumps({"created": created}).encode()
    kind = "application/vnd.oci.image.manifest.v1+json"
    manifest = json.dumps({"mediaType": kind, "config": {"digest": sha(config)}, "layers": [path + tag]}).encode()
    index = json.dumps({"manifests": [
        {"mediaType": kind, "digest": sha(manifest), "platform": {"os": "linux", "architecture": "amd64"}},
        {"mediaType": kind, "digest": B, "platform": {"os": "unknown", "architecture": "unknown"}}]}).encode()
    top = "https://%s/v2/%s/" % (host, path)
    urls = {top + "manifests/" + tag: index, top + "manifests/" + sha(index): index,
            top + "manifests/" + sha(manifest): manifest, top + "blobs/" + sha(config): config}
    return urls, sha(index), sha(manifest), sha(config)


def row(name):
    return next(r for r in ROWS if r.name == name)


def entry(which, version, refs=()):
    return {"row": row(which) if isinstance(which, str) else which, "version": version, "places": ["f"], "refs": list(refs)}


def judged(which, version, web, refs=()):
    e, up = entry(which, version, refs), bu.Upstream(web)
    bu.judge_version(e, up.versions(e["row"], {version}), up)
    return e


def tree(folder, files):
    """Writes {path: text} under the folder and gives the folder back."""
    for path, text in files.items():
        Path(folder, path).parent.mkdir(parents=True, exist_ok=True)
        Path(folder, path).write_text(text, encoding="utf-8")
    return folder


def published(values):
    """The answers of the registry for our chart `ours` 0.1.0 with this values.yaml, and the BOM's line that pins it."""
    body = io.BytesIO()
    with tarfile.open(fileobj=body, mode="w:gz") as archive:
        info = tarfile.TarInfo("ours/values.yaml")
        info.size = len(values)
        archive.addfile(info, io.BytesIO(values.encode()))
    chart = body.getvalue()
    manifest = json.dumps({"layers": [{"mediaType": "application/vnd.cncf.helm.chart.provenance.v1.prov", "digest": B},
                                      {"mediaType": "application/vnd.cncf.helm.chart.content.v1.tar+gzip", "digest": sha(chart)}]}).encode()
    top = "https://ghcr.io/v2/mutex-solutions/charts/ours/"
    return ({top + "manifests/" + sha(manifest): manifest, top + "blobs/" + sha(chart): chart},
            "x: {repo: %scharts, name: ours, version: 0.1.0, digest: %s}\n" % (bu.OURS, sha(manifest)))


def finding(number="CVE-2026-1", severity="HIGH", fixed="1.2"):
    return [number, severity, "golang.org/x/net", "v1.0", fixed]


def scanned(ref="quay.io/x/y:1", fixable=(), unfixed=(), eol=False):
    return {"ref": ref, "name": ref, "eol": eol, "fixable": list(fixable), "unfixed": list(unfixed)}


class RowsTests(unittest.TestCase):
    """The table and this repository."""

    def test_every_third_party_pin_has_a_row(self):
        self.assertEqual(bu.uncovered(ROOT, ROWS), [],
                         "a third-party version is pinned here without a row in ROWS of .github/scripts/bom_upstream.py: say there "
                         "where upstream publishes it and which line we follow")

    def test_every_row_finds_its_pins(self):
        entries = bu.pins([ROOT], ROWS)
        self.assertEqual({e["row"].name for e in entries}, {r.name for r in ROWS})
        self.assertEqual(len({r.name for r in ROWS}), len(ROWS))
        for e in entries:
            self.assertRegex(e["version"], r"^((?:v|release-)?\d|debug$)", e["row"].name)
        # The newest patch of each Kubernetes minor we have node images for, and what the BOM names.
        versions = {e["version"] for e in entries if e["row"].name == "kubernetes"}
        offered = re.search(r"^K8S_VERSIONS = \((.+)\)$", (ROOT / "images/k8s_copy_policy.py").read_text(), re.M).group(1)
        for minor in {v.rsplit(".", 1)[0] for v in re.findall(r"[\d.]+", offered)}:
            newest = max((v for v in re.findall(r"[\d.]+", offered) if v.startswith(minor + ".")), key=bu.numbers)
            self.assertIn(newest, versions)
        self.assertIn(re.search(r"^kubernetes:\n  version: (\S+)", (ROOT / bu.BOM).read_text(), re.M).group(1), versions)

    def test_images_of_the_cluster_chart_and_the_services_cluster_are_pinned_by_digest(self):
        # A tag can be published again. The row reads the digest too, so a new version is not taken with the old one's.
        entries = {e["row"].name: e for e in bu.pins([ROOT], ROWS)}
        for name in ("proxmox-csi-controller", "csi-attacher", "csi-provisioner", "csi-resizer"):
            for ref in entries[name]["refs"] or [""]:
                self.assertRegex(ref, r":v[\d.]+@sha256:[0-9a-f]{64}$", name)
        services = re.search(r"^  kube_vip: (\S+)", (ROOT / bu.INSTALLER).read_text(encoding="utf-8"), re.M).group(1)
        vip = next(e for e in bu.pins([ROOT], ROWS) if e["row"].name == "kube-vip" and e["version"] == services.split("@")[0])
        self.assertEqual(vip["refs"], ["ghcr.io/kube-vip/kube-vip:" + services])
        self.assertRegex(services, r"@sha256:[0-9a-f]{64}$")

    def test_one_pinned_dockerfile_frontend(self):
        entry, = bu.pins([ROOT], [row("dockerfile")])
        self.assertEqual(len(entry["places"]), 6)
        ref, = entry["refs"]
        self.assertRegex(ref, r"^docker.io/docker/dockerfile:1\.\d+\.\d+@sha256:[0-9a-f]{64}$")

    def test_every_alpine_pin_has_the_form_its_row_looks_for(self):
        # Else the run on main says "does not list the pinned version", after the merge.
        self.assertEqual([(e["row"].name, e["version"]) for e in bu.pins([ROOT], ROWS)
                          if e["version"].endswith("-alpine") and not re.fullmatch(e["row"].match, e["version"])], [])

    def test_a_new_component_without_a_row_is_found_wherever_it_is_pinned(self):
        bom = (ROOT / bu.BOM).read_text(encoding="utf-8")
        image = "quay.io/new/thing:v1.0.0@" + A
        for path, old, new, what in (
                (bu.BOM, "components:\n", "components:\n  - name: new\n    chart: {repo: %s, name: new, version: 1.0.0, digest: \"%s\"}\n" % (bu.MIRROR, A), "new"),
                (bu.BOM, "components:\n", "components:\n  - name: new\n    chart: {repo: \"https://charts.test\", name: new, version: 1.0.0, digest: \"%s\"}\n" % A, "new"),
                (bu.CLUSTER, "addonCharts:\n", "x: registry.new.example/team/thing:1.2\naddonCharts:\n", "registry.new.example/team/thing:1.2"),
                (bu.BOM, "\ncapi:\n", "\n  new: \"%s\"\ncapi:\n" % image, "quay.io/new/thing"),
                (bu.BOM, 'addon: "helm:', 'runtime: "other:v1.0.0", addon: "helm:', "other:v1.0.0"),
                (bu.BOM, "    installScript: {", '    tool: {url: "https://get.test/tool-v1.0.0", sha256: %s}\n    installScript: {' % ("c" * 64), "get.test/tool"),
                (bu.BOM, "\nimages:\n", "\n  tool:\n    version: v1.0.0\nimages:\n", "version: v1.0.0"),
                (bu.COMPOSE, "\nservices:\n", "\nservices:\n  new:\n    image: memcached:1.6.0\n", "memcached:1.6.0"),
                (bu.CLUSTER, "addonCharts:\n", "new:\n  repository: quay.io/new/thing\n  tag: v1.0.0\naddonCharts:\n", "v1.0.0"),
                (bu.BOM, "components:\n", "components:\n  - name: new\n    values: {image: {repository: quay.io/new/thing, tag: v1.0.0}}\n", "v1.0.0"),
                (bu.INSTALLER, "pc_versions:\n", "pc_versions:\n  new_operator: v1.0.0\n", "new_operator"),
                (bu.CLUSTER, "addonCharts:\n", "addonCharts:\n  new: {repoURL: \"https://charts.test\", chart: new, version: \"1.0.0\"}\n", "new"),
                (bu.DATABASE, '"8.4" "docker.io/percona/percona-server', '"9" "docker.io/library/mongo:8.0.1"\n "8.4" "docker.io/percona/percona-server', "docker.io/library/mongo:8.0.1"),
                ("internal/cloud/sandbox/build.go", "const (\n", "const (\n\tnewImage = \"acme/new:1.0@%s\"\n" % A, "acme/new:1.0@" + A)):
            with self.subTest(path=path, what=what), tempfile.TemporaryDirectory() as tmp:
                text = (ROOT / path).read_text(encoding="utf-8")
                self.assertIn(old, text)
                Path(tmp, path).parent.mkdir(parents=True)
                Path(tmp, path).write_text(text, encoding="utf-8")
                self.assertEqual(bu.uncovered(tmp, ROWS), [])
                Path(tmp, path).write_text(text.replace(old, new, 1), encoding="utf-8")
                found = bu.uncovered(tmp, ROWS)
                self.assertTrue(found and all(what in f for f in found), found)
        self.assertIn("charts-mirror", bom)

    # Places outside SEARCHED or of a shape no pattern knows: a new pin there needs its row by hand (docs/ci-release.md).
    BY_HAND = {("kubernetes", "installer/playbooks/group_vars/all/defaults.yml"), ("kubernetes", bu.OFFERED), ("kubernetes", bu.CLUSTER),
               ("gateway-api", "deploy/charts/proxmox-kamaji-cluster/templates/gateway-api.yaml"),
               ("haproxy", "deploy/charts/proxcloud-services-gateway/README.md"),
               ("openbao", bu.VAULT_CHART + "README.md"), ("ironic", bu.IRONIC_DOC), ("mariadb", bu.IRONIC_DOC),
               ("gvisor", "deploy/charts/proxcloud-sandbox/templates/node.yaml"), ("gvisor", "deploy/sandbox-cluster/node-setup.yaml")}

    def test_each_place_of_a_row_is_missed_when_it_alone_is_taken_out(self):
        # Not only the row as a whole: the installer's k3s must not hide that the BOM's downloads lost theirs.
        silent = set()
        for r in ROWS:
            for n, (path, _) in enumerate(r.pins):
                rows = [o._replace(pins=r.pins[:n] + r.pins[n + 1:]) if o is r else o for o in ROWS]
                with tempfile.TemporaryDirectory() as tmp:
                    if not bu.uncovered(tree(tmp, {path: (ROOT / path).read_text(encoding="utf-8")}), rows):
                        silent.add((r.name, path))
        self.assertEqual(silent, self.BY_HAND)

    def test_the_images_that_are_scanned_are_the_ones_that_run(self):
        refs = {(e["row"].name, ref) for e in bu.pins([ROOT], ROWS) for ref in e["refs"]}
        compose = re.search(r"^    image: (postgres:\S+)", (ROOT / bu.COMPOSE).read_text(), re.M).group(1)
        self.assertEqual([ref for name, ref in refs if name == "postgres-compose"], [compose])  # and not the postgres:5432 of an address
        gateway = "deploy/charts/proxcloud-services-gateway/"
        chart, readme = ((ROOT / (gateway + n)).read_text() for n in ("values.yaml", "README.md"))
        self.assertIn(("haproxy", re.search(r"^image: (\S+)", chart, re.M).group(1)), refs)
        tag = re.search(r'quay\.io/coreos/etcd, tag: "([^"]+)"', (ROOT / bu.BOM).read_text()).group(1)
        self.assertIn(("etcd", "quay.io/coreos/etcd:" + tag), refs)
        # The README names the version of a digest; one that is not in the chart names nothing.
        moved = lambda text: re.sub(r"(library/haproxy@)sha256:[0-9a-f]{64}", r"\g<1>" + A, text)  # noqa: E731
        for changed in ({gateway + "values.yaml": moved(chart)}, {gateway + "README.md": moved(readme)}):
            files = {path: (ROOT / path).read_text() for path, _ in row("haproxy").pins}
            with self.subTest(changed=sorted(changed)), tempfile.TemporaryDirectory() as tmp:
                self.assertEqual(len(bu.pins([tree(tmp, files)], [row("haproxy")])), 1)
                with self.assertRaisesRegex(bu.Unreadable, "names the version of that digest"):
                    bu.pins([tree(tmp, changed)], [row("haproxy")])

    def test_a_branch_older_than_the_script_is_read_for_what_it_has(self):
        rows = [bu.Row(n, "oci:quay.io/a/" + n, 1, (bu.image("quay.io/a/" + n, "deploy/charts/x/values.yaml"),)) for n in "bc"]
        with tempfile.TemporaryDirectory() as tmp:
            tree(tmp, {"deploy/charts/x/values.yaml": "image: quay.io/a/b:1.2.3\nother: quay.io/a/d:1.0.0\n"})
            self.assertEqual([e["version"] for e in bu.pins([tmp], rows, older=True)], ["1.2.3"])
            self.assertEqual(bu.uncovered(tmp, rows), ["deploy/charts/x/values.yaml line 2: quay.io/a/d:1.0.0"])  # still named
            self.assertEqual(bu.holds_of(tmp, older=True), {})
            with self.assertRaises(OSError):
                bu.holds_of(tmp)

    def test_the_program_of_an_older_branch_may_repeat_the_image_of_its_chart_and_no_other(self):
        run, chart = next(iter(bu.COPIED.items()))
        image = "docker.io/library/haproxy@" + A
        other = "quay.io/new/thing:v1.0.0@" + A
        for go, found in (('x = "%s"\n' % image, []), ('x = "%s"\ny = "%s"\n' % (image, other), ["%s line 2: %s" % (run, other)]),
                          ('x = "%s"\n' % image.replace(A, B), ["%s line 1: %s" % (run, image.replace(A, B))])):
            with self.subTest(go=go), tempfile.TemporaryDirectory() as tmp:
                self.assertEqual(bu.uncovered(tree(tmp, {chart: "image: %s\n" % image, run: go}), ROWS), found)

    def test_our_own_charts_and_images_and_comments_need_no_row(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp, bu.CLUSTER)
            path.parent.mkdir(parents=True)
            path.write_text("a:\n  x: ghcr.io/mutex-solutions/ours:1.0\n  # e.g. quay.io/some/thing:v1\n"
                            '  y: {repoURL: "oci://ghcr.io/mutex-solutions/charts", chart: ours, version: "0.1.0"}\n')
            self.assertEqual(bu.uncovered(tmp, ROWS), [])

    def test_a_pin_that_moved_to_another_place_is_an_error_and_not_a_silent_gap(self):
        with tempfile.TemporaryDirectory() as tmp:
            Path(tmp, "values.yaml").write_text("image: quay.io/a/b:1.2.3  # was quay.io/a/c:1.0.0\n")
            good, gone = (bu.Row(n, "oci:quay.io/a/" + n, 1, (bu.image("quay.io/a/" + n, "values.yaml"),)) for n in "bc")
            self.assertEqual([e["version"] for e in bu.pins([tmp], (good,))], ["1.2.3"])
            with self.assertRaisesRegex(bu.Unreadable, "no pin of c"):
                bu.pins([tmp], (good, gone))
            # Two versions of one component in one file are two pins: the older one is not hidden by the newer.
            Path(tmp, "values.yaml").write_text("a: quay.io/a/b:1.2.3\nb: quay.io/a/b:1.2.4\n")
            self.assertEqual([e["version"] for e in bu.pins([tmp], (good,))], ["1.2.3", "1.2.4"])

    def test_the_holds_in_the_repository_are_complete_and_name_a_component(self):
        # Not whether they still run, nor whether the version is still pinned: that is the check's question. A test must
        # not turn red with the calendar, and a forward merge brings a release line's hold to a main that moved the pin.
        self.assertLessEqual({component for component, _ in bu.holds_of(ROOT)}, {r.name for r in ROWS})

    def test_the_scanner_is_the_one_of_the_security_scan(self):
        texts = [(ROOT / ".github" / n).read_text(encoding="utf-8") for n in ("actions/bom-upstream/action.yml", "workflows/security-scan.yml")]
        for pattern in (r"TRIVY_VERSION: (\S+)", r"TRIVY_SHA256: (\S+)"):
            found, wanted = (set(re.findall(pattern, t)) for t in texts)
            self.assertTrue(found)
            self.assertEqual(found, wanted)


class VersionTests(unittest.TestCase):
    """Recorded answers of 2026-12-25, shortened."""

    KUBERNETES = github("kubernetes/kubernetes", ("v1.38.0", "2026-12-16T14:00:00Z"), ("v1.38.0-rc.1", "2026-12-02T14:00:00Z", "pre"),
                        ("v1.37.4", "2026-12-15T14:00:00Z"), ("v1.36.9", "2026-12-24T14:00:00Z", "draft"), ("v1.36.10", "2026-12-24T14:00:00Z", "pre"),
                        ("v1.36.8", "2026-12-15T13:00:00Z"), ("v1.35.12", "2026-12-15T12:00:00Z"),
                        ("v1.35.11", "2026-11-25T12:00:00Z"), ("v1.35.10", "2026-10-27T12:00:00Z"))

    def test_the_newest_patch_of_the_minor_and_since_when(self):
        e = judged("kubernetes", "1.35.10", Web(self.KUBERNETES))
        self.assertEqual((e["newer"], e["since"], e["newest"]), ("v1.35.12", "2026-11-25", "v1.38.0"))  # since the first newer one
        e = judged("kubernetes", "1.36.8", Web(self.KUBERNETES))  # a draft, a candidate and a newer minor make nothing behind
        self.assertEqual((e["newer"], e["newest"]), (None, "v1.38.0"))

    def test_the_other_lines(self):
        web = Web({**github("k3s-io/k3s", ("v1.36.8+k3s2", "2026-12-20T00:00:00Z"), ("v1.36.8+k3s1", "2026-12-18T00:00:00Z")),
                   **github("clastix/kamaji", ("26.12.4-edge", "2026-12-21T00:00:00Z"), ("26.11.2-edge", "2026-11-09T00:00:00Z")),
                   **github("ahrtr/etcd-defrag", ("v1.0.0", "2026-12-22T00:00:00Z"), ("v0.49.0", "2026-12-09T00:00:00Z"), ("v0.48.0", "2026-10-01T00:00:00Z")),
                   **github("adorsys/keycloak-config-cli", ("v6.6.0", "2026-11-24T00:00:00Z"), ("v6.5.1", "2026-06-01T00:00:00Z"))})
        self.assertEqual(judged("k3s", "v1.36.8+k3s1", web)["newer"], "v1.36.8+k3s2")
        self.assertEqual(judged("kamaji", "26.11.2-edge", web)["newer"], "26.12.4-edge")
        self.assertEqual(judged("etcd-defrag", "v0.48.0", web)["newer"], "v0.49.0")  # the newest of its major
        self.assertEqual(judged("keycloak-config-cli", "6.5.1-26.5.5", web)["newer"], "6.6.0")

    def test_releases_are_read_until_the_pinned_one_is_there(self):
        full = [("v1.37.%d" % n, "2026-12-01T00:00:00Z") for n in range(100)]
        web = Web({**github("kubernetes/kubernetes", *full),
                   **github("kubernetes/kubernetes", *[("v1.36.%d" % n, "2026-11-01T00:00:00Z") for n in range(100)], page=2),
                   **github("kubernetes/kubernetes", ("v1.35.0", "2026-01-01T00:00:00Z"), page=3)})
        self.assertEqual(judged("kubernetes", "1.36.8", web)["newer"], "v1.36.99")
        self.assertEqual(len(web.calls), 2)

    def test_git_tags_with_the_day_in_the_version(self):
        url = "https://api.github.com/repos/google/gvisor/git/matching-refs/tags/release-?per_page=100"
        refs = lambda *tags: json.dumps([{"ref": "refs/tags/release-" + t} for t in tags]).encode()  # noqa: E731
        web = Web({url: (refs("20261116.0", "20261116.0-extra"), {"Link": '<%s&page=2>; rel="next"' % url}),
                   url + "&page=2": refs("20261123.0", "20261225.0")})
        e = judged("gvisor", "20261116.0", web)
        self.assertEqual((e["newer"], e["since"]), ("20261225.0", "2026-11-23"))

    def test_proxmox_iso_follows_amd64_on_the_cluster_minor(self):
        sums = b"".join(b"a" * 64 + b"  proxmox-ve_" + v + b".iso\n" for v in (b"9.2-1", b"9.2-2", b"9.2-3-arm64", b"9.3-1"))
        e = judged("proxmox-ve-iso", "9.2-1", Web({"https://enterprise.proxmox.com/iso/SHA256SUMS": sums}))
        self.assertEqual((e["newer"], e["newest"]), ("9.2-2", "9.3-1"))

    def test_a_helm_index(self):
        index = b"""apiVersion: v1
entries:
  cilium:
  - created: "2026-12-10T10:11:12.5Z"
    digest: aa
    version: 1.20.6
  - created: "2026-12-08T10:11:12.5Z"
    dependencies:
    - name: sub
      version: 9.9.9
    version: 1.18.18
  - created: "2026-11-17T10:11:12.5Z"
    version: 1.18.17
  - version: 1.18.17-rc.0
  - version: 1.18.16
generated: "2026-12-25T00:00:00Z"
"""
        e = judged("cilium", "1.18.16", Web({"https://helm.cilium.io/index.yaml": index}))
        self.assertEqual((e["newer"], e["since"], e["newest"]), ("1.18.18", "2026-11-17", "1.20.6"))

    def test_a_tag_list_page_by_page_with_an_anonymous_token(self):
        first = "https://registry-1.docker.io/v2/valkey/valkey/tags/list?n=1000"
        second = "https://registry-1.docker.io/v2/valkey/valkey/tags/list?last=x&n=1000"
        urls, *_ = oci_image(bu.HUB_MIRROR, "valkey/valkey", "9.0.6", "2026-09-21T01:00:00Z")
        index = next(iter(urls.values()))
        urls[("https://%s/v2/valkey/valkey/manifests/9.0.6" % bu.HUB)] = index
        web = Web({**urls, first: (b'{"tags": ["9.0.5", "9.0.7-alpine", "latest"]}', {"Link": '</v2/valkey/valkey/tags/list?last=x&n=1000>; rel="next"'}),
                   second: b'{"tags": ["9.0.9", "9.0.6", "9.2.2"]}'}, locked=(first, second))
        e = judged("valkey", "9.0.5", web)
        self.assertEqual((e["newer"], e["since"], e["newest"]), ("9.0.9", "2026-09-21", "9.2.2"))

    def test_a_version_upstream_does_not_list_is_never_current(self):
        # A row that names the wrong project would otherwise compare with unrelated numbers.
        with self.assertRaisesRegex(bu.Unreadable, "does not list the pinned version 1.35.9"):
            judged("kubernetes", "1.35.9", Web(self.KUBERNETES))
        with self.assertRaisesRegex(bu.Unreadable, "lists no release"):
            judged("kubernetes", "1.35.9", Web(github("kubernetes/kubernetes", ("nightly", "2026-12-25T00:00:00Z"))))

    def test_an_alpine_tag_is_compared_with_tags_of_its_form(self):
        urls, *_ = oci_image(bu.HUB, "library/haproxy", "3.0.33-alpine", "2026-12-18T00:00:00Z")
        web = Web({**urls, "https://registry-1.docker.io/v2/library/haproxy/tags/list?n=1000": b'{"tags": ["3.0-alpine", "3.0.32-alpine", "3.0.33-alpine", "3.0.34"]}'})
        for pinned, newer in (("3.0-alpine", None), ("3.0.33-alpine", None), ("3.0.32-alpine", "3.0.33-alpine")):
            self.assertEqual(judged("haproxy-databases", pinned, web)["newer"], newer, pinned)

    def test_a_tag_that_was_built_again_is_behind(self):
        urls, index, *_ = oci_image("ghcr.io", "cloudnative-pg/postgresql", "18.7-standard-trixie", "2026-12-20T00:00:00Z")
        web = Web({**urls, "https://ghcr.io/v2/cloudnative-pg/postgresql/tags/list?n=1000": b'{"tags": ["18.7-standard-trixie", "18.7"]}'})
        ref = "ghcr.io/cloudnative-pg/postgresql:18.7-standard-trixie@"
        e = judged("postgresql", "18.7-standard-trixie", web, [ref + index])
        self.assertEqual((e["newer"], e["rebuilt"]), (None, None))
        e = judged("postgresql", "18.7-standard-trixie", web, [ref + A])
        self.assertEqual((e["newer"], e["rebuilt"], e["since"]), (None, index, "2026-12-20"))

    @mock.patch.object(bu, "ROWS", ())
    def test_buildpacks_watch_upstream_amd64_and_scan_both_mirrors(self):
        urls, refs = {}, []
        bom = "release: 0.20.0\nimages:\n"
        for kind, tag in (("builder", "0.3.745"), ("run", "0.1.282")):
            path = f"paketobuildpacks/{kind}-jammy-full"
            answers, index, platform, _ = oci_image(bu.HUB, path, tag)
            urls.update(answers)
            urls[f"https://{bu.HUB}/v2/{path}/tags/list?n=1000"] = json.dumps({"tags": [tag, "latest"]}).encode()
            refs.append(f"ghcr.io/mutex-solutions/proxcloud-buildpacks-{kind}:{tag}@{platform}")
            bom += f'  buildpacks{kind.title()}: "{refs[-1]}"\n'
        scanner = mock.Mock(side_effect=lambda ref: scanned(ref, fixable=[finding()]))
        with tempfile.TemporaryDirectory() as tmp:
            tree(tmp, {bu.BOM: bom, bu.HOLDS: '{"holds": []}'})
            _, entries, problems = bu.check(tmp, bu.Upstream(Web(urls)), "trivy", scanner=scanner, workers=1)
            self.assertEqual(problems, [])
            self.assertEqual([e["state"] for e in entries], ["current", "current"], entries)
            self.assertEqual(scanner.call_args_list, [mock.call(ref) for ref in refs])
            # The upstream index is not the mirrored manifest; changing the latter must be noticed.
            changed = judged(entries[-1]["row"], tag, Web(urls), [refs[-1].replace(platform, index)])
            self.assertEqual(changed["rebuilt"], platform)
            tree(tmp, {bu.BOM: bom[:bom.index("  buildpacksRun:")]})
            with self.assertRaisesRegex(bu.Unreadable, "no pin of buildpacks-run"):
                bu.check(tmp, bu.Upstream(Web(urls)))

    def test_a_pin_without_a_tag_is_compared_with_the_tag_of_its_version(self):
        urls, index, *_ = oci_image(bu.HUB_MIRROR, "library/haproxy", "3.2.29", "2026-12-20T00:00:00Z")
        top = "https://%s/v2/library/haproxy/" % bu.HUB
        urls[top + "manifests/3.2.29"] = next(iter(urls.values()))
        web = Web({**urls, top + "tags/list?n=1000": b'{"tags": ["3.2.29", "3.4.9"]}'})
        for digest, rebuilt in ((index, None), (A, index)):
            self.assertEqual(judged("haproxy", "3.2.29", web, ["docker.io/library/haproxy@" + digest])["rebuilt"], rebuilt)

    def test_ironic_uses_the_metal3_release_tag_when_checking_a_digest(self):
        ironic, = [e for e in bu.pins([ROOT], [row("ironic")])]
        self.assertEqual(ironic["version"], "release-40.0")
        self.assertIn(bu.IRONIC_COMPOSE, ironic["places"])
        tag = ironic["version"]
        urls, index, *_ = oci_image("quay.io", "metal3-io/ironic", tag, "2026-12-20T00:00:00Z")
        web = Web({**urls, "https://quay.io/v2/metal3-io/ironic/tags/list?n=1000":
                   b'{"tags": ["release-39.0", "release-40.0", "release-41.0", "40.0.1.dev1", "latest"]}'})
        e = judged("ironic", tag, web, [bu.IRONIC + "@" + index])
        self.assertEqual((e["newer"], e["rebuilt"], e["newest"]), (None, None, "release-41.0"))
        self.assertIn(("GET", "https://quay.io/v2/metal3-io/ironic/manifests/release-40.0"), web.calls)

    def test_the_token_goes_to_github_only(self):
        web = Web(self.KUBERNETES)
        bu.Upstream(web, "job-token").versions(row("kubernetes"), {"1.36.8"})
        self.assertEqual(web.tokens, ["Bearer job-token"])
        web = Web({"https://helm.cilium.io/index.yaml": b"entries:\n  cilium:\n  - version: 1.19.12\n"})
        bu.Upstream(web, "job-token").versions(row("cilium"), {"1.19.12"})
        self.assertEqual(web.tokens, [None])
        # And not to the host a registry or GitHub redirects to; plain http is never followed.
        request = bu.urllib.request.Request("https://a.test/x", headers={"Authorization": "Bearer t"})
        follow = lambda url: bu.Follow().redirect_request(request, None, 307, "", {}, url)  # noqa: E731
        self.assertFalse(follow("https://b.test/x").has_header("Authorization"))
        self.assertTrue(follow("https://a.test/y").has_header("Authorization"))
        with self.assertRaises(bu.bv.VerifyError):
            follow("http://a.test/y")


class ImageTests(unittest.TestCase):
    def test_docker_hub_names_the_digest_and_its_mirror_serves_it(self):
        urls, index, platform, config = oci_image(bu.HUB_MIRROR, "library/mariadb", "10.6.27")
        head = "https://%s/v2/library/mariadb/manifests/10.6.27" % bu.HUB
        urls[head] = urls.pop("https://%s/v2/library/mariadb/manifests/10.6.27" % bu.HUB_MIRROR)
        web = Web(urls)
        found = bu.Upstream(web).resolve("docker.io/library/mariadb:10.6.27")
        self.assertEqual((found["digest"], found["platform"], found["config"]), (index, platform, config))
        self.assertEqual(found["name"], "mirror.gcr.io/library/mariadb@" + platform)
        self.assertEqual([c for c in web.calls if bu.HUB in c[1]], [("HEAD", head)])  # a HEAD is not counted
        # What the mirror does not have is read from Docker Hub.
        urls, index, platform, _ = oci_image(bu.HUB, "library/mariadb", "10.6.27")
        self.assertEqual(bu.Upstream(Web(urls)).resolve("mariadb:10.6.27")["name"], "docker.io/library/mariadb@" + platform)

    def test_other_bytes_than_the_digest_says_are_refused(self):
        urls, index, platform, _ = oci_image("quay.io", "a/b", "1")
        urls["https://quay.io/v2/a/b/manifests/" + platform] = b'{"config": {"digest": "%s"}}' % A.encode()
        with self.assertRaisesRegex(bu.Unreadable, "other bytes"):
            bu.Upstream(Web(urls)).resolve("quay.io/a/b:1")

    def test_what_a_version_installs(self):
        bom = (ROOT / bu.BOM).read_text(encoding="utf-8")
        images = lambda *args: bu.images_of(entry(*args), bom, lambda r, v: RENDERED)  # noqa: E731
        self.assertEqual(images("k3s", "v1.36.8+k3s1"), ["docker.io/rancher/k3s:v1.36.8-k3s1"])
        etcd = "quay.io/coreos/etcd:v3.6.18@" + A
        self.assertEqual(images("etcd", "v3.6.18", [etcd]), [etcd])  # by the pinned digest
        kube_vip = "ghcr.io/kube-vip/kube-vip:v1.3.2@" + A
        self.assertEqual(images("kube-vip", "v1.3.2", [kube_vip]), [kube_vip])
        found = images("cluster-api-proxmox", "v0.9.2")  # our build of it, as the BOM pins it
        self.assertEqual(len(found), 1)
        self.assertTrue(found[0].startswith(bu.OURS + "proxcloud-capmox:"))
        # A chart's images, without those the BOM replaces (the etcd server) and without prose that only looks like one.
        with self.assertRaisesRegex(bu.Unreadable, "names no image"):
            bu.images_of(entry("cilium", "1.19.12"), bom, lambda r, v: "kind: Deployment\n")
        self.assertEqual(images("kamaji-etcd", "0.19.0"), ["cfssl/cfssl:latest", "ghcr.io/a/sidecar:v1", "quay.io/a/solver:v2", "registry.k8s.io/x/y:v1@" + A])

    def report(self, vulnerabilities=(), os=None, results=None, config=B):
        return {"SchemaVersion": 2, "ArtifactName": "x", "ArtifactType": "container_image",
                "Metadata": {"ImageID": config, **({"OS": os} if os else {})},
                "Results": results if results is not None else [
                    {"Target": "bin", "Class": "lang-pkgs", "Type": "gobinary", "Packages": [{"Name": "stdlib"}], "Vulnerabilities": list(vulnerabilities)}]}

    def scan(self, report, code=0, now=NOW, stderr="", broken=0, name="quay.io/a/b"):
        """broken: how many downloads break off before the one that gives the report."""
        self.runs = 0

        def runner(argv, **options):
            self.argv, self.env, self.runs = argv, options["env"], self.runs + 1
            if self.runs <= broken:
                return subprocess.CompletedProcess(argv, 1, "", "unexpected EOF")
            if report is not None:
                Path(argv[argv.index("--output") + 1]).write_text(json.dumps(report))
            return subprocess.CompletedProcess(argv, code, "", stderr)
        up = mock.Mock()
        up.resolve.return_value = {"name": name + "@" + A, "config": B}
        return bu.scan("quay.io/a/b:1", up, "tools/trivy", runner, now)

    def test_a_fix_is_named_and_what_has_none_is_apart(self):
        def flaw(number, severity, fixed=None):
            return {"VulnerabilityID": number, "PkgName": "stdlib", "InstalledVersion": "v1.26.10", "Severity": severity,
                    **({"FixedVersion": fixed} if fixed else {})}
        flaws = [flaw("CVE-1", "HIGH", "1.26.12"), flaw("CVE-1", "HIGH", "1.26.12"), flaw("CVE-2", "CRITICAL"), flaw("CVE-3", "MEDIUM", "2")]
        for now in (NOW, NOW.replace(year=2028)):  # the re-review date of our own images blocks nothing of upstream's
            found = self.scan(self.report(flaws), now=now)
            self.assertEqual(found["fixable"], [["CVE-1", "HIGH", "stdlib", "v1.26.10", "1.26.12"]])
            self.assertEqual(found["unfixed"], [["CVE-2", "CRITICAL", "stdlib", "v1.26.10", ""]])
        self.assertEqual((self.argv[-1], self.env["TRIVY_CACHE_BACKEND"]), ("quay.io/a/b@" + A, "memory"))
        self.assertIn("--skip-db-update", self.argv)

    def test_an_old_os_is_read_from_a_failed_exit_code_and_a_failed_scanner_is_no_clean_image(self):
        packages = [{"Target": "os", "Class": "os-pkgs", "Type": "debian"}]
        old = {"Family": "debian", "Name": "11.11", "EOSL": True}  # as Trivy 0.76.2 writes it
        self.assertTrue(self.scan(self.report(os=old, results=packages), 1)["eol"])
        self.assertFalse(self.scan(self.report(os={"Family": "debian", "Name": "12.9"}, results=packages))["eol"])
        for report, code in ((None, 1), (None, 0), (self.report(), 1), (self.report(), 2)):
            with self.assertRaises(bu.Unreadable):
                self.scan(report, code)
        for report in (self.report(results=[]), self.report(config=A)):  # nothing was read; another image was
            with self.assertRaises(bu.gate.InvalidReport):
                self.scan(report)

    def test_an_os_without_a_package_scan_is_taken_for_the_known_image_alone(self):
        stream, ironic = {"Family": "centos-stream", "Name": "9"}, "quay.io/metal3-io/ironic"
        self.assertEqual(self.scan(self.report(os=stream), name=ironic)["fixable"], [])
        for report, name in ((self.report(os=stream), "quay.io/a/b"), (self.report(os=stream, results=[]), ironic),
                             (self.report(os={"Family": "debian", "Name": "13"}), ironic)):
            with self.assertRaises(bu.gate.InvalidReport):
                self.scan(report, name=name)

    def test_a_download_that_breaks_off_is_tried_three_times(self):
        self.assertEqual((self.scan(self.report(), broken=2)["fixable"], self.runs), ([], 3))
        with self.assertRaisesRegex(bu.Unreadable, "unexpected EOF"):
            self.scan(self.report(), broken=3)
        self.assertEqual(self.runs, 3)
        self.scan(self.report())  # a report ends it
        self.assertEqual(self.runs, 1)


RENDERED = """
  # image: quay.io/comment/only:v1
        image: "registry.k8s.io/x/y:v1@%s"
        image: cfssl/cfssl:latest
        image: quay.io/coreos/etcd:v3.6.12
        args: [--acme-http01-solver-image=quay.io/a/solver:v2]
          value: ghcr.io/a/sidecar:v1
        description: see docker.io/library/example:v1 for the image
        image: {{ later }}
""" % A


def hold(component="cilium", pinned="1.18.16", since="2026-12-20", until="2027-01-10", why="1.18.18 needs the drill of #1 first"):
    return {"component": component, "pinned": pinned, "since": since, "until": until, "why": why}


class HoldTests(unittest.TestCase):
    def test_a_hold_is_complete_dated_and_short(self):
        load = lambda *holds: bu.load_holds(json.dumps({"holds": list(holds)}))  # noqa: E731
        self.assertEqual(set(load(hold(), hold(pinned="1.19.12"))), {("cilium", "1.18.16"), ("cilium", "1.19.12")})
        self.assertTrue(load(hold(since="2026-12-20", until="2027-03-20")))  # 90 days
        for bad in ([hold(until="2027-03-21")], [hold(until="2026-12-20")], [hold(until="soon")], [hold(why="later")],
                    [hold(), hold()], [{**hold(), "by": "me"}], [{k: v for k, v in hold().items() if k != "until"}], [hold(pinned=1)]):
            with self.assertRaises((bu.Unreadable, ValueError), msg=bad):
                load(*bad)

    def verdict(self, holds=(), today=TODAY, **state):
        e = {**entry("cilium", "1.18.16"), "newer": None, "rebuilt": None, **state}
        return bu.verdict(e, bu.load_holds(json.dumps({"holds": list(holds)})), today)[0]

    def test_what_is_behind_needs_a_hold_that_runs(self):
        self.assertEqual(self.verdict(), "current")
        for state in ({"newer": "1.18.18"}, {"rebuilt": A}):
            self.assertEqual(self.verdict(**state), "behind")
            self.assertEqual(self.verdict([hold()], **state), "held")
            self.assertEqual(self.verdict([hold(pinned="1.18.15")], **state), "behind")  # the hold of another version
            self.assertEqual(self.verdict([hold()], date(2027, 1, 10), **state), "held")  # its last day
            self.assertEqual(self.verdict([hold()], date(2027, 1, 11), **state), "behind")
            self.assertEqual(self.verdict([hold()], date(2026, 12, 19), **state), "behind")

    def test_a_security_fix_waits_thirty_days_at_most(self):
        fix, none = {"images": [scanned(fixable=[finding()])]}, {"images": [scanned(unfixed=[finding(fixed="")])]}
        month, longer = hold(since="2026-12-20", until="2027-01-19"), hold(since="2026-12-20", until="2027-01-20")
        self.assertEqual(self.verdict([month], newer="1.18.18", **fix), "held")
        self.assertEqual(self.verdict([longer], newer="1.18.18", **fix), "behind")
        self.assertEqual(self.verdict([longer], newer="1.18.18", **none), "held")

    def test_what_upstream_has_not_fixed_blocks_nothing_and_a_fix_for_our_own_build_does(self):
        self.assertEqual(self.verdict(images=[scanned(fixable=[finding()], unfixed=[finding(fixed="")])]), "current")
        ours = bu.OURS + "proxcloud-capmox:v0.9.2-pc.2@" + A
        self.assertEqual(self.verdict(images=[scanned(ours, fixable=[finding()])]), "behind")
        self.assertEqual(self.verdict(images=[scanned(ours, unfixed=[finding(fixed="")])]), "current")
        self.assertEqual(self.verdict([hold()], newer="1.18.18", errors=["HTTP 500"]), "unreadable")  # no hold covers that


class MainTests(unittest.TestCase):
    ROWS = (bu.Row("thing", "github:o/thing", 2, (bu.image("quay.io/o/thing", "deploy/platform/platform-bom.yaml"),)),)
    RELEASES = (("v1.0.1", "2026-12-20T00:00:00Z"), ("v1.0.0", "2026-12-01T00:00:00Z"))

    def run_main(self, release="0.18.0", pinned="v1.0.0", holds=(), images=None, web=None, trivy=True, bom="", db_age=1, files=()):
        with tempfile.TemporaryDirectory() as tmp, contextlib.redirect_stdout(io.StringIO()) as out, \
                mock.patch.object(bu, "ROWS", self.ROWS), mock.patch.dict(bu.os.environ, {}, clear=True):
            tree(tmp, dict(files))
            Path(tmp, bu.BOM).parent.mkdir(parents=True)
            Path(tmp, bu.BOM).write_text('release: %s\nimages:\n  thing: "quay.io/o/thing:%s@%s"\n%s' % (release, pinned, self.digests[pinned], bom))
            Path(tmp, bu.HOLDS).write_text(json.dumps({"holds": list(holds)}))
            stamp = (NOW - timedelta(hours=db_age)).isoformat()
            Path(tmp, "db.json").write_text(json.dumps({"Version": 2, "UpdatedAt": stamp, "DownloadedAt": stamp}))
            argv = ["--root", tmp, "--out", tmp + "/out"] + (["--trivy", "t", "--db-metadata", tmp + "/db.json"] if trivy else [])

            def scanner(ref):
                if isinstance(images, Exception):
                    raise images
                return scanned(ref, **(images or {}))
            code = bu.main(argv, web or Web({**self.urls, **github("o/thing", *self.RELEASES)}), scanner=scanner, now=NOW, workers=1)
            files = {p.name: p.read_text() for p in Path(tmp, "out").glob("*")}
        return code, out.getvalue(), files

    def setUp(self):
        self.urls, self.digests = {}, {}
        for version, _ in self.RELEASES:
            urls, self.digests[version], *_ = oci_image("quay.io", "o/thing", version)
            self.urls.update(urls)

    def test_a_release_with_something_behind_is_refused_and_main_only_reports(self):
        code, out, files = self.run_main()
        self.assertEqual(code, 1, out)
        self.assertIn("1 behind without a valid hold", out)
        self.assertIn("| `thing` | `v1.0.0` | `v1.0.1` | 2026-12-20 |", files["issue.md"])
        self.assertIn("attention", files)
        self.assertEqual(json.loads(files["report.json"])["entries"][0]["newer"], "v1.0.1")
        self.assertEqual(self.run_main(release="0.18.0-rc.1")[0], 1)
        code, out, files = self.run_main(release="0.18.0-dev")
        self.assertEqual(code, 0)
        self.assertIn("would be refused", out)
        self.assertIn("attention", files)

    def test_a_chart_of_ours_is_read_as_the_bom_pins_it_too(self):
        # The BOM decides what a site gets: a newer image in deploy/charts does not hide the older one of the pinned chart.
        path = "deploy/charts/ours/values.yaml"
        rows = (self.ROWS[0]._replace(pins=self.ROWS[0].pins + (bu.image("quay.io/o/thing", path),)),)
        with mock.patch.object(self, "ROWS", rows):
            for values, code, said in (("image: quay.io/o/thing:v1.0.1\n", 0, "0 behind"), ("image: quay.io/o/thing:v1.0.0\n", 1, "1 behind"),
                                       ("image: quay.io/o/new:v1\n", 2, "published deploy/charts/ours/values.yaml line 1: quay.io/o/new:v1")):
                with self.subTest(values=values):
                    urls, line = published(values)
                    web = Web({**self.urls, **urls, **github("o/thing", *self.RELEASES)})
                    got, out, files = self.run_main(pinned="v1.0.1", bom=line, web=web, files={path: "image: quay.io/o/thing:v1.0.1\n"})
                    self.assertEqual(got, code, out)
                    self.assertIn(said, files["report.md"])
            web = Web({**self.urls, **github("o/thing", *self.RELEASES)})  # it cannot be read: never skipped
            self.assertEqual(self.run_main(pinned="v1.0.1", bom=line, web=web, files={path: "image: quay.io/o/thing:v1.0.1\n"})[0], 2)

    def test_a_dated_reason_lets_a_release_go(self):
        reason = hold("thing", "v1.0.0")
        code, out, files = self.run_main(holds=[reason])
        self.assertEqual(code, 0, out)
        self.assertNotIn("attention", files)
        self.assertIn("held until 2027-01-10: 1.18.18 needs the drill of #1 first", files["issue.md"])
        self.assertEqual(self.run_main(holds=[{**reason, "since": "2026-10-01", "until": "2026-12-01"}])[0], 1)
        long = {**reason, "until": "2027-03-01"}
        self.assertEqual(self.run_main(holds=[long])[0], 0)
        self.assertEqual(self.run_main(holds=[long], images={"fixable": [finding()]})[0], 1)

    def test_what_could_not_be_read_is_never_current_whatever_the_bom(self):
        no_list = Web(self.urls)
        for release in ("0.18.0", "0.18.0-dev"):
            for case in ({"web": no_list}, {"images": bu.Unreadable("trivy: crashed")}, {"db_age": 30},
                         {"bom": '  new: "quay.io/o/new:v1@%s"\n' % A}, {"holds": [hold("gone", "1.0")]},
                         {"holds": [{**hold("thing", "v1.0.0"), "until": "never"}]}):
                with self.subTest(release=release, case=sorted(case)):
                    self.assertEqual(self.run_main(release=release, **case)[0], 2)
        # A release never passes on the versions alone; main may be asked without a scanner.
        reason = hold("thing", "v1.0.0")
        self.assertEqual(self.run_main(holds=[reason], trivy=False)[0], 2)
        self.assertEqual(self.run_main(release="0.18.0-dev", trivy=False)[0], 0)


class ReportTests(unittest.TestCase):
    def render(self, count=1, package="golang.org/x/net", **state):
        flaws = [["CVE-2026-%d" % n, "CRITICAL" if n == 7 else "HIGH", package, "v1", "2"] for n in range(count)]
        e = {**entry("cilium", "1.18.16"), "newer": "1.18.18", "newest": "1.20.6", "since": None, "rebuilt": None, "state": "behind", "why": "no hold",
             "images": [scanned(fixable=flaws)], **state}
        return ("release/v0.18", "a" * 40, "0.18.0", [e], [], True, NOW)

    def test_every_advisory_is_in_the_report_and_the_issue_has_a_limit(self):
        parts = self.render(2000)
        whole, short = bu.report(*parts), bu.for_issue(*parts)
        self.assertEqual(whole.count("CVE-2026-"), 2000)
        self.assertIn("HIGH `CVE-2026-1` `golang.org/x/net v1, fixed in 2`", whole)
        self.assertLess(whole.index("CRITICAL `CVE-2026-7`"), whole.index("HIGH `CVE-2026-0`"))
        self.assertLessEqual(len(short), bu.MAX_REPORT)
        self.assertIn("1 CRITICAL, 1999 HIGH", short)
        self.assertIn("and 1988 more", short)
        self.assertLessEqual(2 * bu.MAX_REPORT + 2000, 65536)  # two trees and the head of the issue

    def test_a_current_row_names_the_newest_version_outside_its_line(self):
        # The last patch of an old minor is current: only this says that upstream has gone on.
        current = {"state": "current", "newer": None, "why": ""}
        text = bu.report(*self.render(**current))
        self.assertIn("### Current\n\n`cilium` `1.18.16` (newest of all `1.20.6`)", text)
        self.assertIn("- `cilium` `1.18.16` (newest of all `1.20.6`): 0 CRITICAL, 1 HIGH", text)
        self.assertIn("was not scanned: it may carry the fix", text)
        self.assertNotIn("newest of all", bu.report(*self.render(0, **current, newest="1.18.16")))

    def test_every_package_an_advisory_names_keeps_its_own_fix(self):
        flaws = [["CVE-2026-1", "HIGH", package, "v1", fixed] for package, fixed in (("a", "2"), ("b", "3"), ("a", "2"))]
        text = bu.report(*self.render(images=[scanned(fixable=flaws)]))
        self.assertEqual(re.findall(r"HIGH `CVE-2026-1` `([^`]+)`", text), ["a v1, fixed in 2", "b v1, fixed in 3"])
        self.assertIn("0 CRITICAL, 1 HIGH", text)  # one advisory

    def test_the_reason_of_a_hold_notifies_nobody(self):
        text = bu.report(*self.render(state="held", why="until 2027-01-10: ask @someone | <b>"))
        self.assertIn("held until 2027-01-10: ask  someone   ", text)

    def test_text_of_a_registry_stays_text(self):
        text = bu.report(*self.render(1, "x`<img src=y> @someone\n## z"))
        self.assertIn("`x??img src?y? @someone??? z v1, fixed in 2`", text)
        self.assertNotIn("<img", text)
        self.assertNotIn("\n## z", text)


if __name__ == "__main__":
    unittest.main(verbosity=2)
