#!/usr/bin/env python3
"""Give the images of a release their tag, once and only to what this release attested (docker.yml; stdlib only).

  release_images.py tag     put the tag GITHUB_REF_NAME on every image of DIGESTS. An image gets it only when its
                            digest has a build attestation of docker.yml for this very tag and commit that names the
                            image. A tag that exists already is judged by the same rule: it stays when it names such an
                            image (a job that runs again), and anything else stops the job before any tag is set. A tag
                            is never moved. Writes the digests that the tags name to GITHUB_OUTPUT (`digests`).
  release_images.py notes   the lines of the Release text for DIGESTS: the table and the commands that prove it.

DIGESTS holds one line `<sha256>  ghcr.io/<owner>/<image>` per image, as sha256sum writes it. `tag` needs GH_TOKEN
(packages: write, attestations: read), GITHUB_ACTOR and a Docker login to ghcr.io, which gh uses.
The registry has no "create only": between the look at a tag and the write, another writer could still set it. The
attestation shows such an image, because nobody else can sign as this workflow at this tag.
"""
import base64
import hashlib
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import time
import urllib.error
import urllib.parse
import urllib.request

sys.path[:0] = [str(Path(__file__).resolve().parent), str(Path(__file__).resolve().parents[2] / "images")]
import release_policy  # noqa: E402
import vm_publish_stage as stage  # noqa: E402

RECORD = re.compile(r"([0-9a-f]{64})  (ghcr\.io/[a-z0-9-]+/[a-z0-9-]+)")
MANIFESTS = ("application/vnd.oci.image.index.v1+json, application/vnd.oci.image.manifest.v1+json, "
             "application/vnd.docker.distribution.manifest.list.v2+json, "
             "application/vnd.docker.distribution.manifest.v2+json")
LIMIT = 1 << 20
# For a reader's shell. One image at a time, by the digest its tag names now: after "Re-run all jobs" the images of a
# release may come from two attempts, and an attestation lists every image of its own attempt.
CHECK = """tag=%s
for image in %s; do
  digest=$(docker buildx imagetools inspect "$image:$tag" | awk '/^Digest:/ {print $2}')
  gh attestation verify "oci://$image@$digest" \\
    %s \\
    --format json --jq "if any(.[].verificationResult.statement.subject[];
      .name == \\"$image\\" and \\"sha256:\\" + .digest.sha256 == \\"$digest\\")
      then \\"$image:$tag $digest\\" else error(\\"signed as another image\\") end" || echo "NOT CONFIRMED: $image:$tag"
done"""


class Refused(Exception):
    """Why the job stops; the text is shown."""


def records(text):
    """[(image, digest)] of DIGESTS."""
    found = [RECORD.fullmatch(line) for line in text.splitlines()]
    if not found or None in found or len({match[2] for match in found}) != len(found):
        raise Refused("DIGESTS is not one line `<sha256>  <image>` per image")
    return [(match[2], "sha256:" + match[1]) for match in found]


def verify_flags(env):
    """The flags with which gh accepts only an attestation that docker.yml signed at this tag. Never
    --signer-workflow: gh makes a prefix pattern of it (docs/vm-catalog.md)."""
    repository, tag = env["GITHUB_REPOSITORY"], release_policy.release_policy(env["GITHUB_REF_NAME"])["tag"]
    return ["--repo", repository, "--cert-identity",
            "https://github.com/%s/.github/workflows/docker.yml@refs/tags/%s" % (repository, tag),
            "--source-ref", "refs/tags/" + tag, "--deny-self-hosted-runners"]


def unconfirmed(image, digest, env):
    """None when docker.yml at this tag and commit attested this digest under this image's name, else what is known.
    gh fails in the same way without an attestation and when GitHub cannot answer: its failure says nothing about the
    image."""
    argv = ["gh", "attestation", "verify", "oci://%s@%s" % (image, digest), *verify_flags(env),
            "--source-digest", env["GITHUB_SHA"], "--format", "json"]
    for pause in (10, 30, None):  # GitHub may not serve a new attestation at once
        try:
            done = subprocess.run(argv, capture_output=True, text=True, timeout=120)
            failure = done.stderr if done.returncode else None
        except subprocess.TimeoutExpired:
            failure = "gh gave no answer in 120 s"
        if failure is None or pause is None:
            break
        time.sleep(pause)
    if failure is not None:
        print(failure, file=sys.stderr)
        return "gh could not confirm an attestation (its own words are above)"
    want = {"name": image, "digest": {"sha256": digest[len("sha256:"):]}}
    if any(want in result["verificationResult"]["statement"]["subject"] for result in json.loads(done.stdout)):
        return None
    return "its attestation names it as another image"


class _NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):
        raise Refused("the registry sent a redirect")


class Registry:
    def __init__(self, env, base="https://ghcr.io"):
        self.base, self.tokens = base, {}
        self.basic = base64.b64encode((env["GITHUB_ACTOR"] + ":" + env["GH_TOKEN"]).encode()).decode()
        self.client = urllib.request.build_opener(_NoRedirect())

    def send(self, method, path, headers, body=None):
        """(status, content type, body). No answer, a 5xx and a 429 are tried again: every request may be sent twice."""
        for pause in (5, 20, None):
            request = urllib.request.Request(self.base + path, data=body, headers=headers, method=method)
            try:
                try:
                    response = self.client.open(request, timeout=60)
                except urllib.error.HTTPError as error:
                    response = error
                with response:
                    answer = response.status, response.headers.get("Content-Type", ""), response.read(LIMIT + 1)
            except OSError as error:
                answer = 0, "", str(error).encode()
            if pause is None or 0 < answer[0] < 500 and answer[0] != 429:
                break
            time.sleep(pause)
        if len(answer[2]) > LIMIT:
            raise Refused("the registry sent more than a manifest")
        return answer

    def manifests(self, method, image, reference, headers, body=None):
        name = image[len("ghcr.io/"):]
        if name not in self.tokens:
            query = urllib.parse.urlencode({"service": "ghcr.io", "scope": "repository:%s:pull,push" % name})
            status, _, raw = self.send("GET", "/token?" + query, {"Authorization": "Basic " + self.basic})
            if status != 200:
                raise Refused("the registry gave no token for %s (status %d)" % (image, status))
            self.tokens[name] = json.loads(raw)["token"]
        return self.send(method, "/v2/%s/manifests/%s" % (name, reference),
                         {"Authorization": "Bearer " + self.tokens[name], **headers}, body)

    def read(self, image, reference):
        """(digest, content type, manifest), or None when the registry says that there is none. Any other answer
        stops the job: a tag that cannot be read is not a tag that does not exist."""
        status, kind, raw = self.manifests("GET", image, reference, {"Accept": MANIFESTS})
        if status == 200:
            return "sha256:" + hashlib.sha256(raw).hexdigest(), kind, raw
        try:
            stage.absent_tag(status, raw)
        except ValueError:
            raise Refused("cannot tell whether %s has %s (status %d)" % (image, reference, status)) from None
        return None

    def write(self, image, tag, kind, raw):
        status, _, answer = self.manifests("PUT", image, tag, {"Content-Type": kind}, raw)
        if status not in (200, 201):
            raise Refused("the registry did not take %s:%s (status %d: %s)"
                          % (image, tag, status, answer[:300].decode("utf-8", "replace")))


def tag_images(images, registry, env):
    """[(image, digest)] that the release's tag names in the end. Judges every image before it sets the first tag."""
    tag = release_policy.release_policy(env["GITHUB_REF_NAME"])["tag"]
    named, missing = [], []
    for image, digest in images:
        served = registry.read(image, tag)
        if served is None:
            manifest = registry.read(image, digest)
            if manifest is None or manifest[0] != digest:
                raise Refused("the registry does not serve %s@%s" % (image, digest))
            missing.append((image, manifest))
        elif served[0] != digest:
            print("::notice::%s:%s exists and names %s: it is kept if this release attested it" % (image, tag, served[0]))
            digest = served[0]
        why = unconfirmed(image, digest, env)
        if why:
            raise Refused("%s@%s%s: %s. This attempt set no tag. Delete nothing: run the failed job again first "
                          "(docs/ci-release.md, \"A release run that stopped half way\")"
                          % (image, digest, ", which %s names already" % tag if served else "", why))
        named.append((image, digest))
    for image, (digest, kind, raw) in missing:
        registry.write(image, tag, kind, raw)
        served = registry.read(image, tag)
        if served is None or served[0] != digest:
            raise Refused("%s:%s does not name %s after the write" % (image, tag, digest))
        print("%s:%s names %s" % (image, tag, digest))
    return named


def notes(images, env):
    """Markdown without hard-wrapped lines: a Release body keeps every newline as a break."""
    tag = env["GITHUB_REF_NAME"]
    flags = " ".join(verify_flags(env)).replace(" --", " \\\n    --").replace("refs/tags/" + tag, "refs/tags/$tag")
    return "\n".join([
        "", "## Image digests", "", "| Image | Digest |", "|---|---|",
        *("| `%s:%s` | `%s` |" % (image, tag, digest) for image, digest in images), "",
        "This table is for reading: a release text can be edited. The proof is the build attestation. These "
        "commands check it with Docker and the [GitHub CLI](https://cli.github.com), and print the digest of each image "
        "that this release signed:", "",
        "```sh", CHECK % (tag, " ".join(image for image, _ in images), flags),
        "```", ""])


def main(argv, env, registry=None):
    try:
        images = records(env.get("DIGESTS", ""))
        if argv == ["notes"]:
            print(notes(images, env))
        elif argv == ["tag"]:
            named = tag_images(images, registry or Registry(env), env)
            with open(env["GITHUB_OUTPUT"], "a", encoding="utf-8") as output:
                output.write("digests<<END\n%sEND\n" % "".join("%s  %s\n" % (digest[7:], image) for image, digest in named))
            with open(env["GITHUB_STEP_SUMMARY"], "a", encoding="utf-8") as summary:
                summary.write(notes(named, env) + "\n")
        else:
            print(__doc__, file=sys.stderr)
            return 2
    except (Refused, ValueError, KeyError) as error:
        print("::error::%s" % error, file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:], os.environ))
