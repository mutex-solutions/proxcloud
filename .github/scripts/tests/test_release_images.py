"""release_images.py: a release's tag goes only on images this release attested, once, and a job that runs again finishes
the work. With a registry on 127.0.0.1 and a stand-in for gh; no network."""
import hashlib
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import importlib.util
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tempfile
import threading
import unittest
from unittest import mock

SCRIPT = Path(__file__).resolve().parents[1] / "release_images.py"
spec = importlib.util.spec_from_file_location("release_images", SCRIPT)
images = importlib.util.module_from_spec(spec)
spec.loader.exec_module(images)

SHA, TAG, KIND = "c" * 40, "v0.18.0", "application/vnd.oci.image.manifest.v1+json"
API, WEB = "ghcr.io/o/proxcloud-api", "ghcr.io/o/proxcloud-web"
# Answers `gh attestation verify` from FAKE_ATTESTED (one {image: digest} per attestation), as gh 2.108.0 does: every
# attestation that lists the digest, with all its subjects. Only when it is asked for the exact identity and tag, and by
# the job (which takes no --jq) for the commit. FAKE_GH_DOWN is what it says when GitHub cannot answer.
GH = """#!/usr/bin/env python3
import json, os, subprocess, sys
args = sys.argv[1:]
flag = lambda name: args[args.index(name) + 1]
assert args[:2] == ["attestation", "verify"] and "--signer-workflow" not in args and "--deny-self-hosted-runners" in args
assert flag("--cert-identity") == "https://github.com/o/r/.github/workflows/docker.yml@refs/tags/v0.18.0"
assert (flag("--repo"), flag("--source-ref"), flag("--format")) == ("o/r", "refs/tags/v0.18.0", "json")
assert "--jq" in args or flag("--source-digest") == "c" * 40
if os.environ.get("FAKE_GH_DOWN"):
    sys.exit(os.environ["FAKE_GH_DOWN"])
found = [each for each in json.load(open(os.environ["FAKE_ATTESTED"])) if args[2].split("@")[1] in each.values()]
if not found:
    sys.exit("Error: no attestations found")
answer = json.dumps([{"verificationResult": {"statement": {"subject": [
    {"name": name, "digest": {"sha256": digest[7:]}} for name, digest in each.items()]}}} for each in found])
if "--jq" in args:
    sys.exit(subprocess.run(["jq", "-r", flag("--jq")], input=answer, text=True).returncode)
print(answer)
"""
# `docker buildx imagetools inspect <image>:<tag>` from FAKE_TAGS, with the digests of the platforms indented below.
DOCKER = """#!/usr/bin/env python3
import json, os, sys
assert sys.argv[1:4] == ["buildx", "imagetools", "inspect"] and len(sys.argv) == 5
digest = json.load(open(os.environ["FAKE_TAGS"])).get(sys.argv[4]) or sys.exit("ERROR: not found")
print("Name:      %s\\nMediaType: x\\nDigest:    %s\\n\\nManifests:\\n  Digest:   sha256:no" % (sys.argv[4], digest))
"""


def manifest(text):
    """(digest, bytes) of a manifest that differs by `text`."""
    raw = json.dumps({"schemaVersion": 2, "mediaType": KIND, "annotations": {"x": text}}).encode()
    return "sha256:" + hashlib.sha256(raw).hexdigest(), raw


class Handler(BaseHTTPRequestHandler):
    def answer(self, status, body=b"", kind="application/json"):
        self.send_response(status)
        self.send_header("Content-Type", kind)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        served, path = self.server.served, self.path
        if path.startswith("/token?"):
            return self.answer(200, b'{"token": "t"}')
        if self.headers["Authorization"] != "Bearer t":
            return self.answer(401)
        if self.server.failures:
            return self.answer(self.server.failures.pop(0), b"{}")
        if path in served:
            return self.answer(200, served[path], KIND)
        self.answer(404, json.dumps({"errors": [{"code": "MANIFEST_UNKNOWN"}]}).encode())

    def do_PUT(self):
        body = self.rfile.read(int(self.headers["Content-Length"]))
        if self.server.refuse_writes:
            return self.answer(403, b"denied")
        assert self.headers["Content-Type"] == KIND and self.headers["Authorization"] == "Bearer t"
        self.server.writes.append(self.path)
        self.server.served[self.path] = body
        self.answer(201)

    def log_message(self, *args):
        pass


class ReleaseImagesTests(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.dir = Path(directory.name)
        for name, source in (("gh", GH), ("docker", DOCKER)):
            (self.dir / name).write_text(source)
            (self.dir / name).chmod(0o755)
        self.registry = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self.registry.served, self.registry.writes, self.registry.failures = {}, [], []
        self.registry.refuse_writes = False
        threading.Thread(target=self.registry.serve_forever, daemon=True).start()
        self.addCleanup(self.registry.server_close)
        self.addCleanup(self.registry.shutdown)
        self.slept = []
        # The whole module, not time.sleep: subprocess.run with a timeout also waits with it, for a program that ends slowly.
        for patch in (mock.patch.object(images, "time", mock.Mock(sleep=self.slept.append)),
                      mock.patch.dict(os.environ, {"PATH": f"{self.dir}:{os.environ['PATH']}",
                                                   "FAKE_ATTESTED": str(self.dir / "attested"),
                                                   "FAKE_TAGS": str(self.dir / "tags"), "FAKE_GH_DOWN": ""})):
            patch.start()
            self.addCleanup(patch.stop)
        # What the legs pushed under the tag of their run, and what `attest` signed.
        self.api, self.web = self.push(API, "api"), self.push(WEB, "web")
        self.attest({API: self.api, WEB: self.web})

    def path(self, image, reference):
        return "/v2/%s/manifests/%s" % (image.removeprefix("ghcr.io/"), reference)

    def push(self, image, text, tag=None):
        digest, raw = manifest(text)
        self.registry.served[self.path(image, digest)] = raw
        if tag:
            self.registry.served[self.path(image, tag)] = raw
        return digest

    def attest(self, *attestations):
        (self.dir / "attested").write_text(json.dumps(attestations))

    def names(self, image, tag=TAG):
        raw = self.registry.served.get(self.path(image, tag))
        return raw and "sha256:" + hashlib.sha256(raw).hexdigest()

    def run_tag(self, digests=None, **env):
        self.output, self.summary, self.registry.writes = self.dir / "output", self.dir / "summary", []
        for path in (self.output, self.summary):
            path.write_text("")
        env = {"DIGESTS": digests or "%s  %s\n%s  %s\n" % (self.api[7:], API, self.web[7:], WEB), "GITHUB_REF_NAME": TAG,
               "GITHUB_REPOSITORY": "o/r", "GITHUB_SHA": SHA, "GITHUB_ACTOR": "a", "GH_TOKEN": "g",
               "GITHUB_OUTPUT": str(self.output), "GITHUB_STEP_SUMMARY": str(self.summary), **env}
        errors = self.dir / "errors"
        with open(errors, "w", encoding="utf-8") as stream, mock.patch.object(sys, "stderr", stream):
            code = images.main(["tag"], env, images.Registry(env, "http://127.0.0.1:%d" % self.registry.server_port))
        return code, errors.read_text()

    def test_every_attested_image_gets_the_tag_and_its_digest_is_handed_on(self):
        code, errors = self.run_tag()
        self.assertEqual(code, 0, errors)
        self.assertEqual((self.names(API), self.names(WEB)), (self.api, self.web))
        self.assertEqual(self.output.read_text(), "digests<<END\n%s  %s\n%s  %s\nEND\n" % (self.api[7:], API, self.web[7:], WEB))
        self.assertIn("| `%s:%s` | `%s` |" % (API, TAG, self.api), self.summary.read_text())

    def test_a_job_that_stopped_half_way_is_finished_by_running_it_again(self):
        self.push(API, "api", TAG)
        code, errors = self.run_tag()
        self.assertEqual((code, self.registry.writes), (0, [self.path(WEB, TAG)]), errors)
        code, errors = self.run_tag()  # and once more changes nothing
        self.assertEqual((code, self.registry.writes), (0, []), errors)

    def test_running_every_job_again_keeps_the_images_that_have_the_tag(self):
        # "Re-run all jobs" builds new images. The one that has the tag was attested by this release: it stays, the
        # digest that is handed on is its own, and the missing tag is still set.
        first = self.push(API, "api of the first attempt", TAG)
        self.attest({API: first, WEB: self.push(WEB, "web of the first attempt")}, {API: self.api, WEB: self.web})
        code, errors = self.run_tag()
        self.assertEqual((code, self.registry.writes), (0, [self.path(WEB, TAG)]), errors)
        self.assertEqual(self.names(API), first)
        self.assertIn("%s  %s\n%s  %s\n" % (first[7:], API, self.web[7:], WEB), self.output.read_text())
        # Neither attestation lists the images of this release; the commands of the Release text find both.
        self.assertEqual(self.check(), "%s:%s %s\n%s:%s %s\n" % (API, TAG, first, WEB, TAG, self.web))

    def test_a_tag_that_names_a_foreign_image_stops_the_job_before_any_write(self):
        foreign = self.push(WEB, "foreign", TAG)
        swapped = self.api  # attested, but as the other image
        for digest, why in ((foreign, "gh could not confirm an attestation (its own words are above)"),
                            (swapped, "its attestation names it as another image")):
            with self.subTest(digest=digest):
                self.registry.served[self.path(WEB, TAG)] = manifest("foreign" if digest == foreign else "api")[1]
                code, errors = self.run_tag()
                self.assertEqual((code, self.registry.writes, self.output.read_text()), (1, [], ""))
                self.assertIn("::error::%s@%s, which v0.18.0 names already: %s. This attempt set no tag. Delete nothing"
                              % (WEB, digest, why), errors)
                self.assertEqual((self.names(API), self.names(WEB)), (None, digest))

    def test_an_image_without_an_attestation_gets_no_tag_and_neither_do_the_others(self):
        self.attest({API: self.api})
        code, errors = self.run_tag()
        self.assertEqual((code, self.registry.writes, self.slept), (1, [], [10, 30]))
        self.assertIn("no attestations found", errors)

    def test_an_outage_of_github_is_never_told_as_a_foreign_image_and_the_next_run_passes(self):
        # The images are the release's own, with and without the tag; only `gh` cannot say so.
        for tagged in (False, True):
            with self.subTest(tagged=tagged):
                if tagged:
                    self.push(API, "api", TAG)
                    self.push(WEB, "web", TAG)
                before = dict(self.registry.served)
                with mock.patch.dict(os.environ, {"FAKE_GH_DOWN": "HTTP 503: Service Unavailable"}):
                    code, errors = self.run_tag()
                self.assertEqual((code, self.registry.writes, self.registry.served), (1, [], before))
                self.assertIn("HTTP 503: Service Unavailable", errors)
                self.assertIn("gh could not confirm an attestation", errors)
                self.assertIn("Delete nothing: run the failed job again first", errors)
                self.assertNotIn("no attestation", errors)
                code, errors = self.run_tag()
                self.assertEqual((code, len(self.registry.writes)), (0, 0 if tagged else 2), errors)
        timeout = subprocess.TimeoutExpired("gh", 120)
        with mock.patch.object(images.subprocess, "run", side_effect=timeout):
            code, errors = self.run_tag()
        self.assertEqual((code, self.registry.writes), (1, []))
        self.assertIn("gh could not confirm an attestation", errors)

    def test_a_registry_that_cannot_say_is_not_a_missing_tag(self):
        for failures, said in (([403], "cannot tell whether %s has v0.18.0 (status 403)" % API),
                               ([502, 502, 502], "(status 502)"), ([429, 503, 500], "(status 500)")):
            with self.subTest(failures=failures):
                self.registry.failures = list(failures)
                code, errors = self.run_tag()
                self.assertEqual((code, self.registry.writes, self.registry.failures), (1, [], []))
                self.assertIn(said, errors)
        self.registry.failures = [502, 429]  # and two bad answers do not stop a release
        self.assertEqual(self.run_tag()[0], 0)

    def test_a_refused_write_and_a_missing_image_fail(self):
        self.registry.refuse_writes = True
        code, errors = self.run_tag()
        self.assertEqual(code, 1)
        self.assertIn("did not take %s:%s (status 403: denied)" % (API, TAG), errors)
        self.registry.refuse_writes = False
        del self.registry.served[self.path(WEB, self.web)]
        code, errors = self.run_tag()
        self.assertEqual((code, self.registry.writes), (1, []))
        self.assertIn("does not serve " + WEB, errors)

    def test_the_input_is_checked(self):
        line = "%s  %s\n" % (self.api[7:], API)
        for digests in (line + "x\n", line.replace("  ", " "), line.replace("ghcr.io", "example.com"), line + line, "\n"):
            with self.subTest(digests=digests):
                self.assertEqual((self.run_tag(digests)[0], self.registry.writes), (1, []))
        for tag in ("main", "v1", "v0.18.0-rc1", ""):
            with self.subTest(tag=tag):
                self.assertEqual((self.run_tag(GITHUB_REF_NAME=tag)[0], self.registry.writes), (1, []))

    def notes(self, digests, repository="o/r"):
        done = subprocess.run([sys.executable, str(SCRIPT), "notes"], capture_output=True, text=True, env={
            "PATH": os.environ["PATH"], "DIGESTS": digests, "GITHUB_REF_NAME": TAG, "GITHUB_REPOSITORY": repository})
        self.assertEqual(done.returncode, 0, done.stderr)
        return done.stdout, done.stdout.split("```sh\n")[1].split("\n```")[0]

    def check(self):
        """What a reader sees who runs the commands of the Release text on the tags of the registry."""
        (self.dir / "tags").write_text(json.dumps({"%s:%s" % (image, TAG): self.names(image) for image in (API, WEB)}))
        done = subprocess.run(["bash", "-c", self.notes(self.output.read_text().split("END\n")[1])[1]], capture_output=True, text=True)
        return done.stdout

    def test_the_commands_of_the_release_text_judge_every_tag_by_the_digest_it_names(self):
        self.assertEqual(self.run_tag()[0], 0)
        good = "%s:%s %s\n" % (API, TAG, self.api)
        self.assertEqual(self.check(), good + "%s:%s %s\n" % (WEB, TAG, self.web))
        refused = good + "NOT CONFIRMED: %s:%s\n" % (WEB, TAG)
        for text in ("foreign", "api"):  # not signed, and signed as the other image
            with self.subTest(text=text):
                self.registry.served[self.path(WEB, TAG)] = manifest(text)[1]
                self.assertEqual(self.check(), refused)
        del self.registry.served[self.path(WEB, TAG)]
        self.assertEqual(self.check(), refused)

    def test_the_notes_list_the_digests_and_the_guide_has_the_same_commands(self):
        text, _ = self.notes("%s  %s\n" % (self.api[7:], API))
        self.assertTrue(text.startswith("\n## Image digests\n"))  # after the notes, whatever their last line is
        self.assertIn("| `%s:%s` | `%s` |" % (API, TAG, self.api), text)
        root = SCRIPT.parents[2]
        built = sorted(set(re.findall(r'"(proxcloud-[a-z-]+)"\),?$', (root / ".github/scripts/ci_changes.py").read_text(), re.M)))
        self.assertEqual(len(built), 7)
        self.assertIn("proxcloud-function-fetch", built)
        _, commands = self.notes("".join("%s  ghcr.io/mutex-solutions/%s\n" % (self.api[7:], name) for name in built),
                                 "mutex-solutions/proxcloud")
        self.assertIn("```sh\n" + commands.replace("tag=" + TAG, "tag=vX.Y.Z", 1) + "\n```",
                      (root / "docs/ci-release.md").read_text())


if __name__ == "__main__":
    unittest.main(verbosity=2)
