"""The rendered Zot with the real Docker client: who may do what with a pass of the portal, and what the clean-up removes.

HAProxy, in the network of Zot's container, passes everything on and allows everything. Activity puts the Go front
before it. A small token service on this machine signs the passes. The delays are minutes instead of an hour and a
week (cleanup.testDelays), nothing else of the configuration differs.

Needs Docker (with the old image store, or with containerd's, the default of a new Docker 29), Go, helm, openssl 3 and PyYAML.
"""

import base64
from concurrent.futures import ThreadPoolExecutor
import hashlib
from http.client import HTTPConnection
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import io
import json
import os
from pathlib import Path
import re
import socket
import subprocess
import tarfile
import tempfile
from threading import Barrier, Thread
import time
import unittest
from urllib.parse import parse_qs, urlsplit

import yaml

CHART = Path(__file__).resolve().parents[1]
HAPROXY = yaml.safe_load((CHART.parent / "proxcloud-services-gateway/values.yaml").read_text())["image"]
HOST = "registry.example.invalid"
A, B = "a" * 24, "b" * 24  # two projects
NAME = f"pc-registry-test-{os.getpid()}"
REFUSED = "this token has no access to the repository"
INTERVAL, UPLOAD, UNTAGGED = 10, 60, 150  # seconds, the clean-up's
MiB = 1 << 20
MANIFEST = "application/vnd.oci.image.manifest.v1+json"
INDEX = "application/vnd.oci.image.index.v1+json"
asked = []  # the scopes of every GET at the token service


def run(*args, **kw):
    return subprocess.run(args, check=True, stdout=subprocess.PIPE, **kw).stdout


def docker(*args, fails=False, **kw):
    """Its output. With fails, it must not succeed, and the answer is what it printed as the error."""
    result = subprocess.run(["docker", *args], env={**os.environ, "DOCKER_CONFIG": str(folder / "docker")},
                            stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=300, **kw)  # a pull may wait for a login
    if (result.returncode != 0) != fails:
        raise AssertionError(f"docker {args}: {result.stdout!r} {result.stderr!r}")
    return (result.stderr if fails else result.stdout).decode().strip()


def b64(data):
    return base64.urlsafe_b64encode(data).rstrip(b"=")


def sign(*access, key="portal", ends=300, **claims):
    """A pass as the portal signs it. access: "<repository>:<action>,<action>"."""
    now = int(time.time())
    entries = [{"type": "repository", "name": n, "actions": a.split(",")} for n, _, a in (x.rpartition(":") for x in access)]
    body = {"iss": "proxcloud", "sub": "user", "aud": HOST, "iat": now - 60, "exp": now + ends, "access": entries,
            "proxcloud": {"project": A, "kind": "user", "quotaBytes": 1 << 30}, **claims}
    signed = b64(b'{"alg":"EdDSA","typ":"JWT"}') + b"." + b64(json.dumps(body).encode())
    with tempfile.NamedTemporaryFile(dir=folder) as f:  # Ed25519 needs the whole message, so openssl wants a file
        f.write(signed)
        f.flush()
        signature = run("openssl", "pkeyutl", "-sign", "-rawin", "-inkey", str(folder / f"{key}.pem"), "-in", f.name)
    return (signed + b"." + b64(signature)).decode()


class TokenService(BaseHTTPRequestHandler):
    """The portal's side, as docker sees it. The password says who logs in."""

    def do_POST(self):
        """Docker 29 with the containerd image store asks with POST first, and with GET after a 405, which the front says too."""
        self.send_response(405)
        self.send_header("Allow", "GET")
        self.send_header("Content-Length", "0")
        self.end_headers()

    def do_GET(self):
        query = parse_qs(urlsplit(self.path).query)
        scopes = [s for scope in query.get("scope", []) for s in scope.split(" ")]
        login = base64.b64decode(self.headers.get("Authorization", "").removeprefix("Basic ")).decode().partition(":")[2]
        asked.append(scopes)
        project = {"push": A, "pull": A, "other": B, "no rights": A, "no pass": A}.get(login)
        status, answer = 200, {}
        if not project or query.get("service") != [HOST]:
            status, answer = 401, {"errors": [{"code": "UNAUTHORIZED", "message": "unknown token"}]}
        elif any(not s.startswith(f"repository:{project}/") or (login == "pull" and "push" in s) for s in scopes):
            status, answer = 403, {"errors": [{"code": "DENIED", "message": REFUSED}]}
        elif login == "no pass" and scopes:  # the login itself asks for no scope, and works
            answer = {"token": ""}
        elif login == "no rights":
            answer = {"token": sign(), "expires_in": 300}
        else:
            answer = {"token": sign(*(s.removeprefix("repository:") for s in scopes)), "expires_in": 300}
        body = json.dumps(answer).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *_):
        pass


def call(method, path, token=None, body=None, kind=None, *, port=None, **extra):
    """One request to Zot as the front would send it: status, headers, body."""
    connection = HTTPConnection("127.0.0.1", port or RAW, timeout=60)
    headers = {**({"Authorization": f"Bearer {token}"} if token else {}), **({"Content-Type": kind} if kind else {}),
               "Accept": f"{MANIFEST}, {INDEX}", **extra}
    connection.request(method, path, body=body, headers=headers)
    response = connection.getresponse()
    data = response.read()
    connection.close()
    return response.status, response.headers, data


def digest(data):
    return "sha256:" + hashlib.sha256(data).hexdigest()


class Repository:
    """Raw pushes to one repository, each with a pass of its own."""

    def __init__(self, name):
        self.name = name
        self.path = f"/v2/{name}"

    def call(self, method, path, *args, actions="pull,push"):
        return call(method, f"{self.path}/{path}", sign(f"{self.name}:{actions}"), *args)

    def start(self, query=""):
        status, headers, _ = self.call("POST", f"blobs/uploads/{query}")
        return status, urlsplit(headers.get("Location", "")).path

    def blob(self, data):
        status, location = self.start()
        assert status == 202, status
        status, _, answer = call("PUT", f"{location}?digest={digest(data)}", sign(f"{self.name}:pull,push"), data,
                                 "application/octet-stream")
        assert status == 201, (status, answer)
        return {"mediaType": "application/vnd.oci.image.layer.v1.tar", "digest": digest(data), "size": len(data)}

    def manifest(self, layer, extra=""):
        config = json.dumps({"architecture": "amd64", "os": "linux", "rootfs": {"type": "layers", "diff_ids": []}, "x": extra}).encode()
        return json.dumps({"schemaVersion": 2, "mediaType": MANIFEST, "layers": [layer],
                           "config": {**self.blob(config), "mediaType": "application/vnd.oci.image.config.v1+json"}}).encode()

    def tag(self, tag, manifest, kind=MANIFEST):
        return self.call("PUT", f"manifests/{tag}", manifest, kind)

    def image(self, *tags, size=1000):
        """Pushes a new image under the tags. Its digest."""
        manifest = self.manifest(self.blob(os.urandom(size)), os.urandom(8).hex())
        for tag in tags:
            status, _, answer = self.tag(tag, manifest)
            assert status == 201, (status, answer)
        return digest(manifest)

    def has(self, reference, what="manifests"):
        status = self.call("GET", f"{what}/{reference}")[0]
        assert status in (200, 404), status
        return status == 200


def used(name=""):
    """Bytes on the volume, as the front counts them. The clean-up may take a file away in the middle."""
    total = 0
    for path, _, files in os.walk(data / name):
        for file in files:
            try:
                total += os.stat(os.path.join(path, file)).st_size
            except FileNotFoundError:
                pass
    return total


class RegistryTest(unittest.TestCase):
    delays = INTERVAL, UPLOAD, UNTAGGED

    @classmethod
    def setUpClass(cls):
        start_registry(cls.addClassCleanup, *cls.delays)


def start_registry(cleanup, interval, upload, untagged):
    global folder, data, RAW, DOCKER, REQUEST
    temp = tempfile.TemporaryDirectory()
    cleanup(temp.cleanup)
    folder = Path(temp.name)
    data = folder / "data"
    data.mkdir()
    (folder / "config").mkdir()
    for key in ("portal", "other"):
        run("openssl", "genpkey", "-algorithm", "ed25519", "-out", str(folder / f"{key}.pem"))
    values = yaml.safe_load((CHART / "examples/values-enabled.yaml").read_text())
    values |= {"host": HOST, "passPublicKey": run("openssl", "pkey", "-in", str(folder / "portal.pem"), "-pubout").decode(),
               "cleanup": {"testDelays": True, "intervalSeconds": interval, "uploadDelaySeconds": upload, "untaggedDelaySeconds": untagged}}
    docs = list(yaml.safe_load_all(run("helm", "template", "registry", str(CHART), "-n", "registry", "-f", "-",
                                       input=yaml.safe_dump(values).encode())))
    for name, content in next(d for d in docs if d["kind"] == "ConfigMap")["data"].items():
        (folder / "config" / name).write_text(content)
    zot, = next(d for d in docs if d["kind"] == "Deployment")["spec"]["template"]["spec"]["initContainers"]
    REQUEST = int(zot["resources"]["requests"]["memory"].removesuffix("Mi"))

    service = ThreadingHTTPServer(("127.0.0.1", 0), TokenService)
    Thread(target=service.serve_forever, daemon=True).start()
    cleanup(service.server_close)
    cleanup(service.shutdown)
    (folder / "config/front.cfg").write_text(f"""
defaults
  mode http
  timeout connect 5s
  timeout client 60s
  timeout server 60s
listen docker
  bind :8080
  http-response replace-header WWW-Authenticate '^Bearer realm="[^"]*"(.*)' 'Bearer realm="http://127.0.0.1:{service.server_port}/token"\\1'
  server zot 127.0.0.1:5000
listen raw
  bind :8081
  server zot 127.0.0.1:5000
""")
    (folder / "config").chmod(0o755)
    docker("network", "create", NAME)
    cleanup(docker, "network", "rm", NAME)
    cleanup(docker, "rm", "-f", "-v", f"{NAME}-front", f"{NAME}-zot")
    # As the pod runs it. The user is this one and not 65532, so that the test can read and remove the files.
    limits = ("--read-only", "--cap-drop", "ALL", "--security-opt", "no-new-privileges", "--user", f"{os.getuid()}:{os.getgid()}")
    docker("run", "-d", "--name", f"{NAME}-zot", *limits, "--network", NAME, "-p", "127.0.0.1::8080", "-p", "127.0.0.1::8081",
           "-v", f"{folder / 'config'}:/etc/registry:ro", "-v", f"{data}:/var/lib/registry", zot["image"], *zot["args"])
    docker("run", "-d", "--name", f"{NAME}-front", *limits, "--network", f"container:{NAME}-zot",
           "-v", f"{folder / 'config'}:/etc/registry:ro", HAPROXY, "haproxy", "-db", "-f", "/etc/registry/front.cfg")
    for _ in range(60):
        try:
            DOCKER, RAW = (int(docker("port", f"{NAME}-zot", f"{p}/tcp").splitlines()[0].rsplit(":", 1)[1]) for p in (8080, 8081))
            if call("GET", "/v2/")[0] == 401:
                return
        except (OSError, AssertionError):  # an AssertionError: Zot has ended, and with it its ports
            pass
        time.sleep(0.5)
    logs = [subprocess.run(["docker", "logs", "-n", "30", f"{NAME}-{n}"], stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True).stdout
            for n in ("zot", "front")]
    raise AssertionError("Zot does not answer:\n" + "\n".join(logs))


class Passes(RegistryTest):
    """Zot's half of the border between projects."""

    def setUp(self):
        self.repo = Repository(f"{A}/passes")
        self.image = self.repo.image("v1")
        self.path = f"/v2/{A}/passes/manifests/v1"

    def test_only_a_pass_for_this_registry_and_this_repository(self):
        pull = f"{A}/passes:pull"
        self.assertEqual(call("GET", self.path, sign(pull))[0], 200)  # the control
        none = b64(b'{"alg":"none","typ":"JWT"}').decode()
        for name, token in {
            "no pass": None,
            "no rights": sign(),
            "another repository": sign(f"{A}/other:pull"),
            "another project": sign(f"{B}/passes:pull"),
            "a name that is a pattern": sign("**:pull", f"{A}/**:pull", f"{A}/*:pull"),
            "another registry": sign(pull, aud="registry.other.invalid"),
            "another issuer": sign(pull, iss="somebody"),
            "another key": sign(pull, key="other"),
            "over": sign(pull, ends=-5),
            "without an end": sign(pull, exp=None),
            "not signed": f"{none}.{sign(pull).split('.')[1]}.",
        }.items():
            with self.subTest(name):
                self.assertEqual(call("GET", self.path, token)[0], 401)
        for method, path in (("PUT", "manifests/v2"), ("POST", "blobs/uploads/"), ("DELETE", "manifests/v1")):
            with self.subTest(method):
                self.assertEqual(self.repo.call(method, path, b"", actions="pull")[0], 401)

    def test_a_pass_that_is_over_sends_the_client_for_a_new_one(self):
        token = sign(f"{A}/passes:pull", ends=2)
        self.assertEqual(call("GET", self.path, token)[0], 200)
        time.sleep(4)
        status, headers, _ = call("GET", self.path, token)
        self.assertEqual((status, headers["WWW-Authenticate"]), (401,
                         f'Bearer realm="https://{HOST}/token",service="{HOST}",scope="repository:{A}/passes:pull",error="invalid_token"'))

    def test_a_layer_of_another_project(self):
        layer = self.repo.blob(os.urandom(1000))["digest"]
        other = Repository(f"{B}/app")
        self.assertEqual(other.start(f"?mount={layer}&from={A}/passes")[0], 202)  # an ordinary, empty upload
        self.assertEqual(other.start(f"?mount={layer}")[0], 202)
        other.image("v1")
        self.assertFalse(other.has(layer, "blobs"))
        self.assertTrue(self.repo.has(layer, "blobs"))

    def test_the_list_of_all_repositories(self):
        self.assertEqual(call("GET", "/v2/_catalog", sign(f"{A}/passes:pull,push"))[0], 401)
        status, _, body = call("GET", "/v2/_catalog", sign(":pull"))
        self.assertEqual(status, 200)
        self.assertIn(f"{A}/passes", json.loads(body)["repositories"])

    def test_delete(self):
        self.repo.image("v2")
        self.assertEqual(self.repo.call("DELETE", "manifests/v2")[0], 401)
        self.assertEqual(self.repo.call("DELETE", "manifests/v2", actions="delete")[0], 202)
        self.assertFalse(self.repo.has("v2"))
        # Without its last tag an image is still there: only its digest deletes it.
        self.assertEqual(self.repo.call("DELETE", "manifests/v1", actions="delete")[0], 202)
        self.assertTrue(self.repo.has(self.image))
        self.assertEqual(self.repo.call("DELETE", f"manifests/{self.image}", actions="delete")[0], 202)
        self.assertFalse(self.repo.has(self.image))

    def test_the_port_is_closed_to_the_network(self):
        address = docker("inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", f"{NAME}-zot")
        socket.create_connection((address, 8080), 5).close()  # the control
        with self.assertRaises(ConnectionRefusedError):
            socket.create_connection((address, 5000), 5)


class Docker(RegistryTest):
    def setUp(self):
        self.registry = f"127.0.0.1:{DOCKER}"
        self.image = f"{self.registry}/{A}/team/app:{os.urandom(4).hex()}"
        archive = io.BytesIO()
        with tarfile.open(fileobj=archive, mode="w") as tar:
            info = tarfile.TarInfo("data")
            info.size = 40 * MiB
            tar.addfile(info, io.BytesIO(os.urandom(info.size)))
        docker("import", "-", self.image, input=archive.getvalue())
        self.addCleanup(docker, "rmi", "-f", self.image)

    def login(self, password):
        docker("login", self.registry, "-u", "any", "--password-stdin", input=password.encode())
        asked.clear()

    def test_push_and_pull(self):
        self.login("push")
        docker("push", "-q", self.image)
        self.assertEqual(len(asked), 1, asked)
        local = docker("image", "inspect", "-f", "{{.Id}}", self.image)
        docker("rmi", self.image)
        self.login("pull")
        docker("pull", "-q", self.image)
        self.assertEqual(len(asked), 1, asked)
        self.assertEqual(docker("image", "inspect", "-f", "{{.Id}}", self.image), local)

    def test_memory(self):
        """After a push of 40 MiB, Zot's highest use so far is within its request, which is what the scheduler set aside."""
        self.login("push")
        docker("push", "-q", self.image)
        status = Path("/proc", docker("inspect", "-f", "{{.State.Pid}}", f"{NAME}-zot"), "status").read_text()
        now, peak = (int(re.search(rf"^{key}:\s+(\d+) kB$", status, re.M)[1]) / 1024 for key in ("VmRSS", "VmHWM"))
        print(f"Zot after a push of 40 MiB: {now:.0f} MiB, at most {peak:.0f} MiB of the {REQUEST} MiB requested")
        self.assertLess(peak, REQUEST)

    def test_an_empty_pass(self):
        """Why the portal refuses with a 403 and a sentence: after a pass without rights Docker only asks for a new login."""
        for login, said in {"no rights": "unauthorized", "no pass": "token"}.items():
            with self.subTest(login):
                self.login(login)
                answer = docker("push", "-q", self.image, fails=True)
                self.assertIn(said, answer.lower())
                self.assertNotIn(REFUSED, answer)
                self.assertEqual(len(asked), 1, asked)  # one request, not one after the other
                # The rights and not their spelling: one scope "push,pull" from the old image store, two from containerd's.
                rights = {(name, a) for name, _, actions in (s.rpartition(":") for s in asked[0]) for a in actions.split(",")}
                self.assertEqual(rights, {(f"repository:{A}/team/app", a) for a in ("pull", "push")})

    def test_refusals(self):
        self.login("push")
        docker("push", "-q", self.image)
        self.login("pull")
        self.assertIn(REFUSED, docker("push", "-q", self.image, fails=True))
        docker("pull", "-q", self.image)  # the control
        self.login("other")
        self.assertIn(REFUSED, docker("pull", "-q", self.image, fails=True))
        self.assertIn("unauthorized", docker("login", self.registry, "-u", "any", "--password-stdin", input=b"wrong", fails=True).lower())


class CleanUp(RegistryTest):
    """What a pass removes and what it keeps. Every age is that of the push."""

    def until(self, second):
        self.assertLess(time.monotonic() - self.start, second, "this machine is too slow for the times of this test")
        time.sleep(self.start + second - time.monotonic())

    def gone(self, what, exists, seconds):
        ends = time.monotonic() + seconds
        while exists():
            self.assertLess(time.monotonic(), ends, f"{what} is still there after {seconds} s")
            time.sleep(2)

    def test_the_rules(self):
        repos = {n: Repository(f"{A}/clean/{n}") for n in ("deleted", "unfinished", "slow", "fast", "old", "young", "second", "index")}
        self.start = time.monotonic()

        repos["deleted"].call("DELETE", f"manifests/{repos['deleted'].image('v1', size=5 * MiB)}", actions="delete")
        status, location = repos["unfinished"].start()
        self.assertEqual(status, 202)
        token = sign(f"{A}/clean/unfinished:pull,push")
        self.assertEqual(call("PATCH", location, token, bytes(20 * MiB), "application/octet-stream")[0], 202)
        self.assertGreaterEqual(used(f"{A}/clean/unfinished"), 20 * MiB)  # an unfinished upload takes its space at once
        layers = {n: repos[n].blob(os.urandom(1000)) for n in ("slow", "fast")}
        self.assertEqual(repos["fast"].tag("v1", repos["fast"].manifest(layers["fast"]))[0], 201)
        old = repos["old"].image("v1")
        second = repos["second"].image("v1", "kept")
        child = repos["index"].image("child")
        self.assertEqual(repos["index"].call("DELETE", "manifests/child", actions="delete")[0], 202)
        index = json.dumps({"schemaVersion": 2, "mediaType": INDEX, "manifests": [{
            "mediaType": MANIFEST, "digest": child, "size": len(repos["index"].call("GET", f"manifests/{child}")[2])}]}).encode()
        for tag in ("v1", "kept"):
            self.assertEqual(repos["index"].tag(tag, index, INDEX)[0], 201)
        # Many repositories: a pass goes through them one by one, and Zot pauses before each.
        many = [Repository(f"{A}/many/{n}") for n in range(40)]
        lost = [(r, r.blob(os.urandom(100))["digest"]) for r in many]
        pushed = time.monotonic() - self.start

        # The layers came in time, the manifest did not.
        self.until(UPLOAD + 35)
        self.assertFalse(repos["slow"].has(layers["slow"]["digest"], "blobs"))
        self.assertTrue(repos["fast"].has(layers["fast"]["digest"], "blobs"))  # the control
        status, _, answer = repos["slow"].tag("v1", repos["slow"].manifest(layers["slow"]))
        self.assertEqual((status, json.loads(answer)["errors"][0]["code"]), (400, "MANIFEST_BLOB_UNKNOWN"))
        self.gone("the unfinished upload", lambda: used(f"{A}/clean/unfinished") > MiB, 40)
        self.gone("the layer of the deleted image", lambda: used(f"{A}/clean/deleted") > MiB, 40)
        self.gone("the empty repository", lambda: (data / A / "clean/deleted").exists(), 40)
        self.gone("a layer of one of 40 repositories", lambda: any(r.has(d, "blobs") for r, d in lost), 40)

        # The tag moves after the delay: the image goes with the next pass, not after another delay.
        self.assertTrue(repos["old"].has(old))
        self.until(pushed + UNTAGGED + 15)
        self.assertTrue(repos["old"].has(old))  # its tag kept it
        young = repos["young"].image("v1")
        for name in ("old", "young", "second", "index"):
            repos[name].image("v1")
        moved = time.monotonic()
        self.gone("the old image", lambda: repos["old"].has(old), 60)
        time.sleep(max(0, moved + 45 - time.monotonic()))
        self.assertTrue(repos["young"].has(young))  # the control: pushed just now
        self.assertTrue(repos["second"].has(second))
        self.assertTrue(repos["index"].has(digest(index)))
        self.assertTrue(repos["index"].has(child))
        self.assertTrue(repos["old"].has("v1"))
        self.assertEqual([str(p) for p in data.rglob("*") if p.suffix in (".db", ".sqlite")], [])  # no database beside the images


class Activity(RegistryTest):
    """The front under test, not the older binary in the published chart."""

    delays = 6, 10, 18

    @classmethod
    def setUpClass(cls):
        super().setUpClass()
        run("go", "test", "-c", "-o", folder / "front", "./internal/registryfront", cwd=CHART.parents[2])

    def setUp(self):
        self.repo = Repository(f"{A}/{self._testMethodName.lower().replace('_', '-')}")
        self.path = self.repo.path + "/manifests/"
        self.user = sign(self.repo.name + ":pull,push", proxcloud={"kind": "user", "project": A, "quotaBytes": 4 << 30})
        self.portal = sign(self.repo.name + ":pull,delete", proxcloud={"kind": "portal"})
        self.front = None
        self.addCleanup(self.stop)
        self.start()

    def stop(self):
        if self.front:
            self.front.stdin.close()
            self.assertEqual(self.front.wait(timeout=10), 0)
            self.front.stdout.close()

    def start(self):
        self.stop()
        self.front = subprocess.Popen([folder / "front", "-test.run=^TestChartFront$"], cwd=folder,
                                      stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True,
                                      env={**os.environ, "REGISTRY_TEST_HOST": HOST, "REGISTRY_TEST_ZOT": f"http://127.0.0.1:{RAW}"})
        self.port = urlsplit(self.front.stdout.readline().strip()).port
        self.assertIsNotNone(self.port)
        self.seen = ""

    def poll(self, over=False):
        status, _, data = call("GET", "/activity?ack=" + self.seen, self.portal, port=self.port)
        self.assertEqual(status, 200)
        batch = json.loads(data)
        self.assertEqual(batch["over"], over, batch)
        self.assertNotEqual(self.seen, batch["seen"])
        self.seen = batch["seen"]
        return self.seen

    def put(self, tag, body):
        status, headers, data = call("PUT", self.path + tag, self.user, body, MANIFEST, port=self.port)
        self.assertEqual(status, 201, data)
        self.assertEqual(headers["Docker-Content-Digest"], digest(body))
        return digest(body)

    def head(self, ref, port=None):
        status, headers, _ = call("HEAD", self.path + ref, self.portal, port=port or self.port)
        self.assertIn(status, (200, 404))
        if status == 200:
            self.assertTrue(headers["Docker-Content-Digest"])
            return headers["Docker-Content-Digest"]

    def delete(self, tag, image, seen, **extra):
        return call("DELETE", self.path + tag, self.portal, port=self.port, **{"If-Match": image, "Seen": seen}, **extra)[0]

    def test_changed_since_poll(self):
        layer = self.repo.blob(b"changes")
        old, new = (self.repo.manifest(layer, i) for i in (1, 2))
        image = self.put("x", old)
        for changes in ((old,), (new, old)):
            seen = self.poll()
            for body in changes:
                self.put("x", body)
            self.assertEqual(self.delete("x", image, seen), 412)
            self.assertEqual(self.head("x"), image)
        for method, ref in (("GET", image), ("HEAD", "x")):
            seen = self.poll()
            self.assertEqual(call(method, self.path + ref, self.user, port=self.port)[0], 200)
            self.assertEqual(self.delete("x", image, seen, **{"Not-Pulled": "1"}), 412)
        seen = self.poll()
        self.assertEqual(self.head("x"), image)  # the portal's read does not count
        self.assertEqual(self.delete("x", image, seen, **{"Not-Pulled": "1"}), 202)

    def test_template_tag(self):
        repo = Repository(f"t/{A}/{'a' * 20}")
        layer = repo.blob(b"template")
        first, second = (repo.manifest(layer, i) for i in (1, 2))
        tag = repo.path + "/manifests/build-1"
        build = sign(repo.name + ":pull,push", proxcloud={"kind": "build", "project": A, "tag": "build-1", "quotaBytes": 4 << 30})
        for body, want in ((first, 201), (second, 409), (first, 201)):
            status, _, answer = call("PUT", tag, build, body, MANIFEST, port=self.port)
            self.assertEqual(status, want, answer)
        sandbox = sign(repo.name + ":pull", proxcloud={"kind": "sandbox", "project": A})
        status, headers, _ = call("HEAD", tag, sandbox, port=self.port)
        self.assertEqual(status, 200)
        self.assertEqual(headers["Docker-Content-Digest"], digest(first))

    def test_index_pull_since_poll(self):
        layer = self.repo.blob(b"platforms")
        parts = [self.repo.manifest(layer, i) for i in (1, 2)]
        for i, part in enumerate(parts):
            self.put(f"child-{i}", part)
        index = json.dumps({"schemaVersion": 2, "mediaType": INDEX, "manifests": [
            {"mediaType": MANIFEST, "digest": digest(part), "size": len(part)} for part in parts]}).encode()
        self.assertEqual(self.repo.tag("x", index, INDEX)[0], 201)
        for method, ref in (("HEAD", digest(parts[1])), ("GET", "child-0")):
            seen = self.poll()
            self.assertEqual(call(method, self.path + ref, self.user, port=self.port)[0], 200)
            self.assertEqual(self.delete("x", digest(index), seen, **{"Not-Pulled": "1"}), 412)
            self.assertEqual(self.head("x"), digest(index))
        seen = self.poll()
        self.assertEqual(self.head("child-0"), digest(parts[0]))  # portal reads do not count
        self.assertEqual(self.delete("x", digest(index), seen, **{"Not-Pulled": "1"}), 202)

    def test_checked_unlink(self):
        """SC1: age is measured from the push. Neither an alias nor an index loses its image."""
        targets, kept = {}, {}

        def group(age):
            image = self.repo.image(age, "keep-" + age)
            targets[age] = kept["keep-" + age] = kept[image] = image
            child = self.repo.image("child")
            kept[child] = child
            index = json.dumps({"schemaVersion": 2, "mediaType": INDEX, "manifests": [{
                "mediaType": MANIFEST, "digest": child, "size": len(self.repo.call("GET", "manifests/child")[2])}]}).encode()
            for name in ("index-" + age, "keep-index-" + age):
                self.assertEqual(self.repo.tag(name, index, INDEX)[0], 201)
            self.assertEqual(self.delete("child", child, self.poll()), 202)
            targets["index-" + age] = kept["keep-index-" + age] = kept[digest(index)] = digest(index)
            targets["only-" + age] = self.repo.image("only-" + age)

        def check(live):
            for tag in targets:
                self.assertIsNone(self.head(tag))
            for ref, image in kept.items():
                self.assertEqual(self.head(ref), image, ref)
            for age in ("old", "young"):
                image = targets["only-" + age]
                self.assertEqual(self.head(image), image if age in live else None)

        def gone(image, seconds):
            end = time.monotonic() + seconds
            while self.head(image):
                self.assertLess(time.monotonic(), end, image)
                time.sleep(0.2)

        group("old")
        # Delete just after an actual pass in this repository, not during one.
        marker = self.repo.image("marker")
        self.assertEqual(self.delete("marker", marker, self.poll()), 202)
        gone(marker, 40)
        group("young")
        seen = self.poll()
        for tag, image in targets.items():
            self.assertEqual(self.delete(tag, image, seen), 202)
        check({"old", "young"})
        gone(targets["only-old"], 14)
        check({"young"})
        gone(targets["only-young"], 30)
        check(set())

    def test_attached(self):
        """Zot keeps a signature when its image is gone, so the portal removes it, through the front. A signature of cosign's
        older form stays too: its image may be in another repository, and Zot's deleteReferrers would not know."""
        image = self.repo.image("v1")
        manifest = json.loads(self.repo.manifest(self.repo.blob(b"signature")))
        manifest["subject"] = {"mediaType": MANIFEST, "digest": image, "size": 1}
        signature = self.put(digest(json.dumps(manifest).encode()), json.dumps(manifest).encode())
        older = self.repo.image(f"sha256-{'c' * 64}.sig")
        marker = self.repo.image("marker")
        self.assertEqual(self.delete("v1", image, self.poll()), 202)
        end = time.monotonic() + 60
        while self.head(image):
            self.assertLess(time.monotonic(), end, "the image without a tag is still there")
            time.sleep(0.5)
        # Two more passes at least: the marker goes after the image.
        self.assertEqual(self.delete("marker", marker, self.poll()), 202)
        while self.head(marker):
            self.assertLess(time.monotonic(), end, "the marker is still there")
            time.sleep(0.5)
        time.sleep(2 * self.delays[0] + 2)
        self.assertEqual(self.head(signature), signature)
        self.assertEqual(self.head(f"sha256-{'c' * 64}.sig"), older)
        status, _, data = call("GET", f"{self.repo.path}/referrers/{image}", self.portal, port=self.port)
        self.assertEqual((status, [m["digest"] for m in json.loads(data)["manifests"]]), (200, [signature]))
        self.assertEqual(call("DELETE", self.path + signature, self.portal, port=self.port)[0], 202)
        self.assertIsNone(self.head(signature))

    def test_push_versus_delete(self):
        """SC2: race identical and different pushes beside a HEAD-only control through the stand-in."""
        layer = self.repo.blob(b"race")
        old, new = (self.repo.manifest(layer, i) for i in (1, 2))
        # The short cleanup interval must not take the blobs between races.
        self.put("keep-old", old)
        self.put("keep-new", new)
        gate = Barrier(2, timeout=20)

        def push(body):
            gate.wait()
            return self.put("x", body)

        def delete(control, seen):
            gate.wait()
            if not control:
                return self.delete("x", digest(old), seen)
            if self.head("x", RAW) != digest(old):
                return 412
            return call("DELETE", self.path + "x", self.portal)[0]

        with ThreadPoolExecutor(2) as pool:
            for control in (False, True):
                for body in (new, old):
                    lost = 0
                    for i in range(1000):
                        self.put("x", old)
                        seen = self.poll()
                        if i % 2:
                            put, drop = pool.submit(push, body), pool.submit(delete, control, seen)
                        else:
                            drop, put = pool.submit(delete, control, seen), pool.submit(push, body)
                        self.assertIn(drop.result(), (202, 412))
                        pushed = put.result()
                        actual = self.head("x")
                        self.assertIn(actual, (None, pushed))
                        lost += actual is None
                    print(f"control={control}, same={body == old}: {lost}/1000 lost")
                    self.assertEqual(lost > 0, control)

    def test_restart_and_overflow(self):
        """SC6: neither reusing poll number one nor losing an unrelated note lets a stale delete through."""
        body = self.repo.manifest(self.repo.blob(b"restart"))
        self.put("keep", body)
        image = self.put("x", body)
        seen = self.poll()
        for _ in range(100):
            self.start()
            self.assertEqual(self.delete("x", image, seen), 412)
            fresh = self.poll()
            self.assertTrue(fresh.endswith(".1"))
            self.assertNotEqual(seen, fresh)
            self.assertEqual(self.delete("x", image, seen), 412)
            self.assertEqual(self.head("x"), image)
            seen = fresh
        self.assertEqual(self.delete("x", image, seen), 202)
        for _ in range(100):
            self.put("x", body)
            self.put("y", body)
            seen = self.poll()
            for i in range(4):  # six notes including x and y awaiting acknowledgment
                self.put(f"other-{i}", body)
            self.assertEqual(self.delete("y", image, seen), 202)
            self.put("overflow", body)
            self.assertEqual(self.delete("x", image, seen), 412)
            fresh = self.poll(over=True)
            self.assertEqual(self.delete("x", image, seen), 412)
            self.assertEqual(self.delete("x", image, fresh), 202)


if __name__ == "__main__":
    unittest.main()
