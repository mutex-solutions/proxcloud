"""Build inputs of the GitHub runner image. Release review fills these in; env or CLI cannot authorize them."""
import json
import re
from pathlib import Path

SLUG = "ubuntu-2404-runner"
INPUT_FILE = Path(__file__).resolve().parent / "runner-release" / "inputs-v1.json"


def unique(pairs):
    result = dict(pairs)
    if len(result) != len(pairs):
        raise ValueError("duplicate runner release field")
    return result


def inputs(raw):
    if not 0 < len(raw) <= 16384:
        raise ValueError("invalid runner input metadata length")
    doc = json.loads(raw.decode("utf-8"), object_pairs_hook=unique)
    if (not isinstance(doc, dict) or set(doc) != {"schema", "slug", "reviewed"} or type(doc["schema"]) is not int
            or doc["schema"] != 1 or doc["slug"] != SLUG):
        raise ValueError("unsupported runner input metadata")
    provisioning(doc["reviewed"])  # same grammar as the builder, including all pins
    return doc["reviewed"]


def reviewed_inputs():
    # No env/CLI override and no read for ordinary image builds.
    with INPUT_FILE.open("rb") as f:
        return inputs(f.read(16385))


def provisioning(release):
    """Render one guest-only provisioning script; nothing is downloaded by this renderer."""
    version = r"[1-9][0-9]*\.[0-9]+\.[0-9]+"
    digest = r"[0-9a-f]{64}"
    if not isinstance(release, dict) or set(release) != {"runner", "runner_sha256", "go", "go_sha256", "ubuntu_sha256", "images"}:
        raise ValueError("runner release pins not reviewed")
    if not all(isinstance(release[k], str) and re.fullmatch(rx, release[k]) for k, rx in
               (("runner", version), ("go", version), ("runner_sha256", digest), ("go_sha256", digest), ("ubuntu_sha256", digest))):
        raise ValueError("invalid runner or tool release pin")
    refs = release["images"]
    if not isinstance(refs, list) or not 1 <= len(refs) <= 16 or not all(isinstance(ref, str) and
            re.fullmatch(r"docker\.io/[a-z0-9_-]+/[a-z0-9_-]+@sha256:" + digest, ref) for ref in refs) or len(set(refs)) != len(refs):
        raise ValueError("digest-pinned public base images required")
    return """#!/bin/sh
set -eu
umask 022
export DEBIAN_FRONTEND=noninteractive
apt-get update -qq
apt-get install -y --no-install-recommends ca-certificates curl git docker.io docker-buildx docker-compose-v2
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
cd "$tmp"
curl -fLsS --proto '=https' --proto-redir '=https' 'https://github.com/actions/runner/releases/download/v{runner}/actions-runner-linux-x64-{runner}.tar.gz' -o runner.tgz
curl -fLsS --proto '=https' --proto-redir '=https' 'https://go.dev/dl/go{go}.linux-amd64.tar.gz' -o go.tgz
printf '%s  %s\\n' '{runner_sha256}' runner.tgz '{go_sha256}' go.tgz | sha256sum -c -
install -d /opt/actions-runner /opt/hostedtoolcache/go/{go}/x64
tar --no-same-owner -xzf runner.tgz -C /opt/actions-runner
/opt/actions-runner/bin/installdependencies.sh
test "$(/opt/actions-runner/bin/Runner.Listener --version)" = '{runner}'
tar --no-same-owner --strip-components=1 -xzf go.tgz -C /opt/hostedtoolcache/go/{go}/x64
touch /opt/hostedtoolcache/go/{go}/x64.complete
systemctl enable --now docker.service
""".format(**release) + "".join("docker pull --platform linux/amd64 '%s'\n" % ref for ref in refs)
