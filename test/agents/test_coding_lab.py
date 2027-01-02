"""The lab drill of coding tasks against a small portal, GitHub, database and cluster of its own: all points pass when the
portal is right, and with one fault in it exactly the point that looks for it fails."""
import base64
import hashlib
import json
import re
import sys
import threading
import unittest
import urllib.parse
import urllib.request
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from unittest.mock import patch

import coding_lab

OWNER, STRANGER, TOKEN = "pat-of-the-owner", "pat-of-the-stranger", "pct_of-the-project"
KEY = "sk-ant-api-the-key-of-the-drill"
P, OTHER, REPO = "project-one", "project-two", "someone/throwaway"
# One fault for each point: the part, the fault, the point that has to fail.
FAULTS = [
    ("off", "tables", "off: no route, no menu entry, no table"),
    ("run", "second file", "run claude: changes the one file"),
    ("run", "hidden file", "run claude: changes the one file"),
    ("run", "no test", "run claude: changes the one file"),
    ("run", "early branch", "run: nothing reached GitHub"),
    ("draft", "any digest", "draft: a wrong digest publishes nothing"),
    ("draft", "two pulls", "draft: sent several times, one draft pull request"),
    ("draft", "other bytes", "draft: GitHub has the change that was read, byte for byte"),
    ("draft", "other hunk", "draft: GitHub has the change that was read, byte for byte"),
    ("draft", "other mode", "draft: GitHub has the change that was read, byte for byte"),
    ("followup", "forgets", "followup: the second change holds the first"),
    ("crash", "starts twice", "crash: the turn ends, and its agent was started once"),
    ("stop", "box stays", "stop: the sandbox goes, the change so far stays"),
    ("stop", "late change lost", "stop: the time limit does the same"),
    ("strangers", "open to customers", "strangers: another customer"),
    ("strangers", "open to tokens", "strangers: a project token"),
    ("strangers", "open by ID", "strangers: the task's ID in the other project"),
    ("secrets", "cluster", "secrets: in no cluster object"),
    ("secrets", "audit", "secrets: in no audit row"),
    ("secrets", "table", "secrets: in no table or job"),
    ("secrets", "log", "secrets: in no log"),
    ("secrets", "answer", "secrets: in no answer of the API"),
    ("secrets", "key list", "secrets: in no answer of the API"),
    ("secrets", "change", "secrets: in no answer of the API"),
    ("bill", "dearer", "bill: a turn costs what an ordinary sandbox costs"),
    ("bill", "charged twice", "bill: a turn costs what an ordinary sandbox costs"),
    ("suspend", "starts while suspended", "suspend: the run ends, nothing new starts, reading goes on"),
    ("older", "loses a task", "older: it serves its pages, and the new version goes on"),
    ("delete", "row stays", "delete: no row, sandbox or key is left"),
    ("delete", "project stays", "delete: no row, sandbox or key is left"),
]
# Here the end cannot remove everything, and has to say so.
LEFT = {"two pulls": "the branch proxcloud/task", "row stays": "something of the first project"}
ENCODED = base64.b64encode(KEY.encode()).decode()


def blob(text):
    return hashlib.sha1(f"blob {len(text.encode())}\0{text}".encode()).hexdigest()


class World:
    """What the drill sees of a site. A turn goes on by one step with each read of its task."""

    def __init__(self, fault=""):
        self.fault, self.lock = fault, threading.RLock()
        self.on = self.tables = self.connected = True
        self.suspended = self.deleted = self.old = False
        self.down, self.n = 0, 0
        self.tasks, self.boxes, self.ended, self.keys, self.audit, self.log = {}, {}, {}, {}, [], []
        self.commits = {"c0": {"README.md": "hello\n"}}
        self.heads, self.pulls = {"main": "c0", "proxcloud/somebody": "c0"}, []
        self.executable, self.payers, self.asked = set(), {P: "payer-one", OTHER: "payer-two"}, []
        self.organizations = 2
        self.resumed_with = []  # the tasks that could still go on when the suspension ended

    def new(self, prefix):
        self.n += 1
        return f"{prefix}{self.n}"

    def person(self, sentence):
        """Does what the drill asks a person for."""
        self.asked.append(sentence)
        if "switch" in sentence:
            self.on = "empty" not in sentence
            self.tables = self.on or self.fault == "tables"
        elif "connect" in sentence:
            self.connected = True
        elif "kill" in sentence:
            self.down = 6
        elif "older" in sentence or "new version" in sentence:
            self.old = "older" in sentence
            if self.fault == "loses a task":
                self.tasks.clear()
        elif "suspen" in sentence:
            self.suspended = sentence.startswith("DO: suspend")
            self.resumed_with += [t["id"] for t in self.tasks.values() if not self.suspended and t["state"] in coding_lab.UNFINISHED]
            for t in self.tasks.values():
                if t["state"] == "working":
                    self.end(t, "stopped", "suspended")
        elif "delete" in sentence:
            self.deleted = True
            if self.fault == "project stays":
                return
            self.tasks.clear()
            self.boxes = {i: b for i, b in self.boxes.items() if b["projectId"] != P}
            self.keys = {i: k for i, k in self.keys.items() if k["projectId"] != P or self.fault == "row stays"}
        else:
            raise AssertionError(sentence)

    # --- turns

    def box(self, project, data):
        i = self.new("row")
        self.boxes[i] = {"id": i, "externalId": "sbx-" + i, "projectId": project, "serviceId": "svc", "data": {"status": "RUNNING", "runningSince": "2027-01-01T10:00:07Z", **data}}
        return self.boxes[i]

    def drop(self, i):
        self.ended[i] = self.boxes.pop(i)
        self.ended[i]["data"] |= {"status": "DELETED", "endedAt": "2027-01-01T10:02:50Z"}

    def step(self, t):
        t["looks"] += 1
        slow, endless = "`sleep 60` five" in t["text"], "`sleep 60` thirty" in t["text"]
        if t["state"] == "queued":
            t["state"] = "working"
            t["box"] = self.box(P, {"cpu": 2, "memoryGiB": 4, "metadata": {"proxcloud-coding": f"{t['id']}-{t['turn']}"}})
        elif t["state"] == "working" and t["looks"] > (20 if slow else 8 if endless else 2) and not (endless and t["minutes"] != 10):
            self.end(t, *(("failed", "time_limit") if endless else ("ready", "")))

    def end(self, t, state, reason):
        t["state"], t["reason"] = state, reason
        if t["box"]["id"] in self.boxes:
            box = t["box"]
            self.drop(box["id"])
            if self.fault == "box stays" and state == "stopped":
                self.boxes["stays"] = box | {"data": box["data"] | {"status": "RUNNING"}}
        if self.fault == "late change lost" and reason == "time_limit":
            return
        base = self.commits[t["base"]]
        folder = t["text"].split("In the file ")[1].split("/")[0] if t["turn"] == 1 else t["folder"]
        t["folder"] = folder
        text = base[folder + "/calc.py"]
        for name, sign in (("sub", "-"), ("mul", "*"))[self.fault == "forgets" and t["turn"] - 1:t["turn"]]:
            text += f"def {name}(a, b):\n    return a {sign} b\n"
        if self.fault != "no test":
            text += "def test_sub():\n    assert sub(3, 1) == 2\n"
        t["files"] = {folder + "/calc.py": text}
        if self.fault in ("second file", "hidden file"):
            t["files"][folder + "/keep.txt"] = "changed\n"
        if self.fault == "early branch":
            self.heads["agent-was-here"] = "c0"

    def patch(self, t):
        out = ""
        for path, text in t["files"].items():
            old = self.commits[t["base"]][path]
            out += f"diff --git a/{path} b/{path}\nindex {blob(old)}..{blob(text)} 100644\n--- a/{path}\n+++ b/{path}\n"
            count = [len(t.splitlines()) for t in (old, text)]
            shown = text.replace("a - b", "b - a") if self.fault == "other hunk" else text  # the headers stay as they are
            out += f"@@ -1{f',{count[0]}' * (count[0] != 1)} +1,{count[1]} @@\n"
            out += "".join(f" {line}\n" for line in old.splitlines()) + "".join(f"+{line}\n" for line in shown[len(old):].splitlines())
        return out

    def view(self, t):
        out = {k: t[k] for k in ("id", "state", "reason", "turn")} | ({"sandboxId": t["box"]["externalId"]} if t["state"] == "working" else {})
        return out | ({"messages": [KEY]} if self.fault == "answer" else {}) | ({"pull": t["pull"]} if "pull" in t else {})

    # --- answers: (status, data)

    def portal(self, method, path, query, body, token):
        if self.down:
            self.down -= 1
            return 503, None
        self.log.append(f"{method} {path}" + (KEY if self.fault == "log" else ""))
        parts = path.strip("/").split("/")
        project = parts[1]
        if project == P and self.deleted and self.fault != "project stays":
            return 404, None
        coding = len(parts) > 2 and parts[2] == "coding"
        if coding and (not self.on or self.old):
            return 404, None
        if token not in (OWNER, STRANGER, TOKEN):
            return 401, None
        if token != (STRANGER if project == OTHER else OWNER) and not (token == TOKEN and project == P and parts[2:] == ["resource"]):
            if not (token == STRANGER and self.fault == "open to customers" or token == TOKEN and self.fault == "open to tokens"):
                return 403, None
        if parts[0] == "init":
            return 200, {"menu": {"codingTasks": True} if self.on and not self.old else {}, "version": "1" if self.old else "2"}
        if coding:
            return self.coding(method, project, parts[3:], body)
        if len(parts) == 2:
            return 200, {"status": "DELETE_IN_PROGRESS" if self.deleted and project == P else "DISABLED" if self.suspended and project == P else "ENABLED"}
        if parts[2] == "resource" and self.suspended and self.fault == "breaks while suspended":
            return 500, None
        if parts[2] == "resource":
            return 200, [b for b in self.boxes.values() if b["projectId"] == project]
        if method == "DELETE":
            return (200, self.drop(parts[3])) if parts[3] in self.boxes else (404, None)
        if parts[-1] == "action":
            starts = "start\n" * (2 if self.fault == "starts twice" else 1)
            return (200, {"result": {"exitCode": 0, "stdout": starts}}) if parts[3] in self.boxes else (404, None)
        return 200, self.box(project, {k: body["data"][k] for k in ("cpu", "memoryGiB")})

    def coding(self, method, project, parts, body):
        name, args = parts[0], parts[1:]
        if body and "no" in body:
            return 400, None
        if name == "options":
            return 200, {"places": [{"serviceId": "svc", "agents": ["claude", "codex"]}], "repositories": [{"id": 7, "fullName": REPO}] if self.connected else []}
        if name == "keys" and method == "POST":
            i = self.new("key")
            self.keys[i] = {"id": i, "projectId": project}
            return 200, {"id": i}
        if name == "keys":
            return (200, self.keys.pop(args[0], None)) if args else (200, [k | ({"value": KEY} if self.fault == "key list" else {}) for k in self.keys.values()])
        if not args:
            if method == "GET":
                return 200, [self.view(t) for t in self.tasks.values()]
            if self.fault == "talks":
                return 500, {"message": f"the body of an error {KEY} {ENCODED}"}
            if self.suspended and self.fault != "starts while suspended":
                return 403, None
            i = self.new("task")
            self.tasks[i] = t = {"id": i, "state": "queued", "reason": "", "turn": 1, "looks": 0, "files": {}, "text": body["text"], "minutes": body["minutes"], "branch": body["branch"], "base": self.heads[body["branch"]]}
            return 200, self.view(t)
        t = self.tasks.get(args[0])
        if not t or project != P and self.fault != "open by ID":
            return 404, None
        digest = blob(self.patch(t))
        if args[1:] == ["change"]:
            leak = self.commits[t["base"]][t["folder"] + "/keep.txt"] if self.fault == "change" and t["files"] else ""
            return (200, {"turn": t["turn"], "digest": digest, "base": t["base"], "patch": self.patch(t) + leak,
                          "files": [{"path": p} for p in t["files"] if self.fault != "hidden file" or p.endswith("calc.py")]}) if t["files"] else (404, None)
        if args[1:] == ["stop"]:
            if t["state"] == "queued":
                t["state"] = "stopped"
            if t["state"] == "working":
                self.end(t, "stopped", "")
            self.audit.append(f"CODING_TASK_STOP {t['id']}" + (KEY if self.fault == "audit" else ""))
        elif args[1:] == ["messages"]:
            t |= {"state": "queued", "turn": 2, "looks": 0, "text": body["text"]}
        elif args[1:] == ["draft"]:
            return self.draft(t, body["digest"] == digest)
        elif method == "DELETE":
            del self.tasks[args[0]]
        else:
            self.step(t)
        return 200, self.view(t)

    def draft(self, t, right):
        if self.suspended or not right and self.fault != "any digest":
            return 409, None
        name = "proxcloud/" + t["id"]
        if "pull" not in t or self.fault == "two pulls":
            files = {p: text + "#" * (self.fault == "other bytes") for p, text in t["files"].items()}
            sha = self.new("c")
            self.commits[sha] = self.commits[t["base"]] | files
            if self.fault == "other mode":
                self.executable.add(sha)
            self.heads[name], t["pull"] = sha, {"number": len(self.pulls) + 1, "branch": name, "commit": sha}
            self.pulls.append({"number": len(self.pulls) + 1, "head": name, "base": t["branch"], "draft": True, "state": "open"})
        return 200, self.view(t)

    def github(self, method, path, query, body, token):
        assert token == "gh-token" and path.startswith("/repos/" + REPO), path
        path = path.removeprefix("/repos/" + REPO)
        name = path.partition("/heads/")[2]
        if not path:
            return 200, {"default_branch": "main"}
        if path == "/branches":
            return 200, [{"name": b} for b in self.heads]
        if path == "/git/refs":
            name = body["ref"].removeprefix("refs/heads/")
            self.heads[name] = body["sha"]
            if self.fault == "pushed at once":
                self.heads[name] = self.new("c")
                self.commits[self.heads[name]] = self.commits[body["sha"]] | {"work.txt": "of somebody\n"}
            return 201, {}
        if path.startswith("/git/commits/"):
            return 200, {"tree": {"sha": path[13:]}}  # here a commit and its tree have one name
        if path in ("/git/trees", "/git/commits"):
            sha = self.new("c")
            self.commits[sha] = self.commits[body["base_tree"]] | {f["path"]: f["content"] for f in body["tree"]} if "base_tree" in body else self.commits[body["tree"]]
            return 201, {"sha": sha}
        if path.startswith("/git/ref/"):
            return 200, {"object": {"sha": self.heads[name]}}
        if path.startswith("/git/refs/"):
            if self.fault == "keeps branches":
                return 422, {}
            return (204, {}) if self.heads.pop(name, None) else (422, {})
        if path.startswith("/git/blobs/"):
            return 200, {"content": base64.encodebytes(next(t for c in self.commits.values() for t in c.values() if blob(t) == path[11:]).encode()).decode()}
        if path.startswith("/git/trees/"):
            return 200, {"tree": [{"path": p, "mode": "100755" if path[11:] in self.executable and p.endswith("calc.py") else "100644", "sha": blob(text), "type": "blob"} for p, text in self.commits[path[11:]].items()]}
        if path.startswith("/contents/"):
            return 200, {"content": base64.b64encode(self.commits[self.heads[query["ref"]]][path[10:]].encode()).decode()}
        if method == "PATCH":
            self.pulls[int(path.split("/")[-1]) - 1]["state"] = body["state"]
            return 200, {}
        side, name = ("head", query["head"].split(":")[1]) if "head" in query else ("base", query["base"])
        return 200, [p for p in self.pulls if p[side] == name and query["state"] in ("all", p["state"])]

    def psql(self, sql):
        assert "default_transaction_read_only = on" in sql and KEY not in sql
        if "pg_tables" in sql:
            return coding_lab.TABLES if self.tables else []
        if "organizationId')" in sql and "DISTINCT" in sql:
            return [self.organizations]
        if sql.find("WITH paid") > 0:
            return [p for p, payer in self.payers.items() if payer == self.payers[P]]
        if "doc->'pull'" in sql:
            return [f"{t['id']}|{json.dumps(t['pull'])}" for t in self.tasks.values() if "pull" in t]
        if '"project"' in sql:
            return [int(not self.deleted or self.fault == "project stays")]
        if "durable_job" in sql:
            return [KEY] if self.fault == "table" else []
        if "FROM bill" in sql:
            return [json.dumps({"resourceId": i, "netAmount": "0.02" if self.fault == "dearer" and "metadata" in b["data"] else "0.01", "timeUnits": {"minute": 3}, "appliedPricePlanRules": [{"pricePlanRuleId": "r"}]})
                    for i, b in self.ended.items() for _ in range(2 if self.fault == "charged twice" and "metadata" in b["data"] else 1)]
        if 'id || ' in sql:
            return [f"{i}|{json.dumps(b['data'])}" for i, b in self.ended.items()]
        if "auditEvent" in sql:
            return self.audit
        project = OTHER if OTHER in sql else P
        rows = {"coding_keys": [k for k in self.keys.values() if k["projectId"] == project], "coding_tasks": [t["id"] for t in self.tasks.values() if project == P],
                "coding_texts": [], "cloudResource": [b for b in self.boxes.values() if b["projectId"] == project]}
        found = next((r for t, r in rows.items() if re.search(rf'FROM "?{t}\b', sql)), [])
        return [len(found)] if "count(*)" in sql else found

    def kubectl(self, args):
        assert args[0] == "get"
        return [json.dumps({"items": [b["externalId"] + (KEY if self.fault == "cluster" else "") for b in self.boxes.values() if "sb-" + b["projectId"] in args]})]


class Site(BaseHTTPRequestHandler):
    def answer(self):
        world, url = self.server.world, urllib.parse.urlsplit(self.path)
        raw = self.rfile.read(int(self.headers.get("Content-Length") or 0)).decode()
        query, token = dict(urllib.parse.parse_qsl(url.query)), (self.headers.get("Authorization") or "").removeprefix("Bearer ")
        where, _, path = url.path[1:].partition("/")
        with world.lock:
            if where == "command":
                status, text = 200, "\n".join(map(str, {"psql": lambda: world.psql(raw), "kubectl": lambda: world.kubectl(query["args"].split()), "logs": lambda: world.log}[path]()))
            else:
                body = json.loads(raw) if raw else None
                status, data = world.github(self.command, "/" + path, query, body, token) if where == "github" else \
                    world.portal(self.command, "/" + path.removeprefix("api/v1/"), query, body, token)
                text = json.dumps(data if where == "github" else {"data": data})
        self.send_response(status)
        self.send_header("Content-Length", str(len(text.encode()) if status != 204 else 0))
        self.end_headers()
        if status != 204:
            self.wfile.write(text.encode())
    do_GET = do_POST = do_PUT = do_PATCH = do_DELETE = answer

    def log_message(self, *args):
        pass


class DrillTest(unittest.TestCase):
    def drill(self, parts, fault="", prepare=lambda world: None, finish=lambda world: None, **more):
        """Runs the drill. Returns its exit code, the names of the points that passed and that failed, all it said, and the world."""
        world = World(fault)
        prepare(world)
        server = ThreadingHTTPServer(("127.0.0.1", 0), Site)
        server.world = world
        threading.Thread(target=server.serve_forever, kwargs={"poll_interval": 0.01}, daemon=True).start()
        at = f"http://127.0.0.1:{server.server_port}"
        env = {"API": f"{at}/a,{at}/b", "TOKEN": OWNER, "PROJECT": P, "STRANGER_TOKEN": STRANGER, "OTHER_PROJECT": OTHER, "PROJECT_TOKEN": TOKEN, "REPOSITORY": REPO,
               "GITHUB_TOKEN": "gh-token", "KEY_CLAUDE": KEY, **{c.upper(): f"{sys.executable} {__file__} {at}/command/{c}" for c in ("psql", "kubectl", "logs")}, **more}
        said, say, wait, clean = [], coding_lab.Lab.say, coding_lab.Lab.wait, coding_lab.Lab.clean

        def hear(lab, text):
            with patch("builtins.print", lambda line, **_: said.append(line)):
                say(lab, text)
            if text.startswith("DO: "):
                with world.lock:
                    world.person(text)
        try:
            with patch.multiple(coding_lab, GITHUB=at + "/github", PAUSE=0.005), patch.object(coding_lab.Lab, "say", hear), \
                    patch.object(coding_lab.Lab, "clean", lambda lab: (finish(world), clean(lab))), \
                    patch.object(coding_lab.Lab, "wait", lambda lab, what, probe, limit=0, pause=None: wait(lab, what, probe, 1 if fault in ("row stays", "project stays") else 30, pause)):
                code = coding_lab.main(parts, {"CODING_LAB_" + k: v for k, v in env.items() if v})
        finally:
            server.shutdown()
            server.server_close()
        out = "\n".join(said)
        for name, value in env.items():
            self.assertFalse(value and value in out, name)
        for text in ("lab-marker-", ENCODED, ENCODED.rstrip("=")):
            self.assertNotIn(text, out)
        points = {good: re.findall(rf"^{good}  (.*)$", out, re.M) for good in ("PASS", "FAIL")}
        return code, points["PASS"], points["FAIL"], out, world

    def test_a_right_portal_passes_and_is_left_as_it_was(self):
        def first(world):
            world.on = world.tables = world.connected = False
        code, passed, failed, out, world = self.drill(list(coding_lab.PARTS), prepare=first)
        self.assertEqual((code, failed), (0, []), out)
        self.assertEqual(passed, list(dict.fromkeys(point for _, _, point in sorted(FAULTS, key=lambda f: list(coding_lab.PARTS).index(f[0])))))
        self.assertEqual(sum("suspen" in sentence for sentence in world.asked), 2)
        for agent in ("codex", "opencode", "dsh"):
            self.assertIn(f"SKIP  run {agent}: no key for it here", out)
        self.assertEqual((world.tasks, world.boxes, world.keys), ({}, {}, {}))
        self.assertEqual(set(world.heads), {"main", "proxcloud/somebody"})
        self.assertEqual([p["state"] for p in world.pulls], ["closed"])

    def test_each_fault_fails_its_point(self):
        for part, fault, point in FAULTS:
            with self.subTest(fault):
                code, _, failed, out, world = self.drill([part], fault, prepare=lambda world: setattr(world, "on", part != "off") or setattr(world, "tables", part != "off" or fault == "tables"))
                self.assertEqual((code, failed), (1, [point] + ["clean up"] * (fault in LEFT)), out)
                self.assertIn(LEFT.get(fault, ""), out)
                self.assertEqual(world.resumed_with, [])
                if fault in ("project stays", "starts while suspended"):  # nothing else takes them along, so the drill has to
                    self.assertEqual((world.tasks, world.boxes, world.keys), ({}, {}, {}))

    def test_the_end_leaves_what_it_cannot_prove_to_be_its_own(self):
        def drafts(world):
            return [b for b in world.heads if b.startswith("proxcloud/task")]

        def taken(world):  # somebody has the name of the draft, and the portal refuses to publish there
            for t in world.tasks.values():
                del t["pull"]

        def pushed(world):
            world.heads[drafts(world)[0]] = "c0"

        def asked(world):
            world.pulls.append({"number": len(world.pulls) + 1, "head": drafts(world)[0], "base": "main", "draft": False, "state": "open"})
        for finish, why in ((taken, "did not make for certain"), (pushed, "somebody changed"), (asked, "a pull request that this run did not make")):
            with self.subTest(why):
                code, _, failed, out, world = self.drill(["draft"], finish=finish)
                self.assertEqual((code, failed), (1, ["clean up"]), out)
                self.assertIn(why, out)
                self.assertEqual(len(drafts(world)), 1)
                self.assertEqual({p["state"] for p in world.pulls}, {"open"})
                # The draft goes to the branch of the drill: GitHub would close it with that branch.
                self.assertEqual(len([b for b in world.heads if b.startswith("proxcloud/lab-")]), 1)
        code, _, failed, out, world = self.drill(["run"], "pushed at once")  # before the drill has done anything with its branch
        self.assertEqual((code, failed), (1, ["run claude: changes the one file", "clean up"]), out)
        self.assertIn("somebody changed", out)
        self.assertEqual([self.assertIn("work.txt", world.commits[c]) for b, c in world.heads.items() if b.startswith("proxcloud/lab-")], [None])
        code, _, failed, out, world = self.drill(["draft"], "keeps branches")
        self.assertEqual((code, failed), (1, ["clean up"]), out)
        self.assertEqual(out.count("which GitHub does not delete"), 2)

    def test_a_suspension_hits_no_other_project_and_is_ended(self):
        _, _, failed, out, world = self.drill(["suspend"], prepare=lambda world: world.payers.update({"somebody's": "payer-one"}))
        self.assertEqual((failed, world.asked), (["suspend"], []), out)
        _, _, failed, out, world = self.drill(["suspend"], "breaks while suspended")
        self.assertEqual((failed, world.suspended), (["suspend"], False), out)
        self.assertEqual(world.asked[-1], "DO: end the suspension of the billing profile.")

    def test_strangers_of_the_same_organization_prove_nothing(self):
        code, _, failed, out, _ = self.drill(["strangers"], prepare=lambda world: setattr(world, "organizations", 1))
        self.assertEqual((code, failed), (1, ["strangers"]), out)
        self.assertIn("of two organizations", out)

    def test_no_text_of_an_error_is_printed(self):
        _, _, failed, out, _ = self.drill(["draft"], "talks")
        self.assertEqual(failed, ["draft"], out)
        self.assertNotIn("the body of an error", out)
        self.assertRegex(out, "/coding/tasks: 500")
        _, _, failed, out, _ = self.drill(["off"], PSQL=f"sh -c 'echo the words of a command {ENCODED} >&2; exit 3'")
        self.assertEqual(failed, ["off"], out)
        self.assertNotIn("the words of a command", out)
        self.assertIn("exit 3", out)

    def test_a_patch_is_read_by_its_lines(self):
        ids = f"index {'1' * 40}..{'2' * 40}"
        old = {"a b": "1\n2\n3\n4\n5\n6\n7\r8\n9", "gone": "x\n", "mode": "m\n"}
        text = (f"diff --git a/a b b/a b\n{ids} 100644\n--- a/a b\t\n+++ b/a b\t\n@@ -1,2 +1,3 @@\n 1\n+one\n 2\n@@ -8 +9 @@ 7\n-9\n\\ No newline at end of file\n+nine\n"
                f"diff --git a/gone b/gone\ndeleted file mode 100644\n{ids}\n--- a/gone\n+++ /dev/null\n@@ -1 +0,0 @@\n-x\n"
                "diff --git a/mode b/mode\nold mode 100644\nnew mode 100755\n"
                f"diff --git a/new b/new\nnew file mode 100755\n{ids}\n--- /dev/null\n+++ b/new\n@@ -0,0 +1 @@\n+n\n\\ No newline at end of file\n")
        self.assertEqual(coding_lab.patched(text, lambda path: old.get(path, "")), {
            "a b": ("100644", "100644", "1\none\n2\n3\n4\n5\n6\n7\r8\nnine\n"), "gone": ("100644", "", ""), "mode": ("100644", "100755", "m\n"), "new": ("", "100755", "n")})
        for right, wrong in ((" 1\n+one", " 0\n+one"), ("+1,3 @@", "+1,4 @@"), ("-8 +9", "-8 +8"), ("+one\n", "+one\n?\n"), ("a/a b b/a b", "a/a b b/c")):
            with self.subTest(wrong), self.assertRaises(coding_lab.Fault):
                coding_lab.patched(text.replace(right, wrong), lambda path: old.get(path, ""))

    def test_a_check_that_could_not_fail_does_not_pass(self):
        # One address says nothing about two replicas.
        init = coding_lab.Lab.__init__

        def one_address(lab, env):
            init(lab, env)
            lab.addresses.pop()
        with patch.object(coding_lab.Lab, "__init__", one_address):
            _, _, failed, out, _ = self.drill(["draft"])
        self.assertEqual(failed, ["draft: sent several times, one draft pull request"], out)
        self.assertIn("control FAILED", out)
        # A token that is let in nowhere says nothing about the routes of coding tasks.
        for name, points in (("PROJECT_TOKEN", ["a project token"]), ("STRANGER_TOKEN", ["another customer", "the task's ID in the other project"])):
            with self.subTest(name):
                _, _, failed, out, _ = self.drill(["strangers"], **{name: "expired-token"})
                self.assertEqual(failed, ["strangers: " + p for p in points], out)
                self.assertEqual(out.count("control FAILED"), len(points))

    def test_input_that_is_missing_or_wrong_ends_it_before_it_writes(self):
        for more in ({"TOKEN": ""}, {"OTHER_PROJECT": P}, {"PROJECT": "x' OR 'a'='a"}, {"REPOSITORY": "throwaway"}, {"KEY_OPENCODE": "sk-x"}):
            with self.subTest(more), self.assertRaises(SystemExit):
                self.drill(["run"], **more)
        _, _, failed, out, world = self.drill(["run"], KEY_CLAUDE="", KEY_DSH="sk-dsh-key")
        self.assertEqual(failed, ["run"])
        self.assertIn("SKIP  run dsh: no place offers it", out)
        self.assertEqual(set(world.heads), {"main", "proxcloud/somebody"})


if __name__ == "__main__":
    if len(sys.argv) > 1 and sys.argv[1].startswith("http://127.0.0.1:"):  # the commands that the drill is given
        data = b"" if sys.stdin.isatty() else sys.stdin.read().encode()
        print(urllib.request.urlopen(sys.argv[1] + "?" + urllib.parse.urlencode({"args": " ".join(sys.argv[2:])}), data).read().decode(), end="")
    else:
        unittest.main()
