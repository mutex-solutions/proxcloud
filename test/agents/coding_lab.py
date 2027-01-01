#!/usr/bin/env python3
"""The lab drill of coding tasks: real agents, real sandboxes and a real GitHub repository, seen from outside the portal.

  python3 test/agents/coding_lab.py PART...      for example: run draft followup stop

Parts, in the order that wastes least:
  off        before the switch is set for the first time: no route, no menu entry, no table; the same calls after it is set
  run        each agent that has a key changes one file, and nothing reaches GitHub
  draft      a wrong digest, then the draft sent several times at once: one branch, one draft pull request, the change as read
  followup   a second message builds on the first change
  crash      the API is killed while the agent works: the turn ends, and its agent was started once
  stop       a stop, and a time limit of 10 minutes: the sandbox goes, the change so far stays
  strangers  every route from the other project and with a project token
  secrets    the model key and a marker of the repository are in no answer, log, audit row, table or cluster object
  bill       a turn costs what an ordinary sandbox of the same size costs
  suspend    a suspension ends the run. Only where the billing profile pays for the first project and for no other
  older      an older version on the same database, and the new one again
  delete     DESTROYS THE FIRST PROJECT, when you delete it: nothing of it is left

Each point prints PASS or FAIL, what was seen, and its control: what shows that the check can fail. A point whose control
fails is a FAIL. What the script cannot do itself it asks for in one sentence ("DO: ...") and goes on when it sees the effect.

Input by environment. None of these values is printed.
  CODING_LAB_API             addresses of the API, a comma between them: one for each replica
  CODING_LAB_TOKEN           full-scope personal access token of a manager of the first project
  CODING_LAB_PROJECT         its ID
  CODING_LAB_STRANGER_TOKEN  the same of another customer, who manages only the other project
  CODING_LAB_OTHER_PROJECT   its ID, in an organization of its own. Coding tasks are on for both projects, and both have the sandbox provider
  CODING_LAB_PROJECT_TOKEN   a project access token (pct_...) of the first project, level manage
  CODING_LAB_REPOSITORY      owner/name of a throwaway repository with a first commit, where GitHub offers draft pull requests
  CODING_LAB_GITHUB_TOKEN    GitHub token for this repository: Contents and Pull requests, write
  CODING_LAB_KEY_CLAUDE, _CODEX, _OPENCODE, _DSH    API keys of the vendors, with a low spending limit. An agent without one is left out
  CODING_LAB_MODEL_CLAUDE, _CODEX, _OPENCODE        models. OpenCode needs one as provider/model
  CODING_LAB_PSQL            command that runs SQL from its stdin on the portal's database, for example "ssh db psql portal"
  CODING_LAB_KUBECTL         kubectl of the sandbox cluster with rights to read, for example "kubectl --context sandboxes"
  CODING_LAB_LOGS            command that prints the log of every API process since the drill began (only for `secrets`)
A private authority of the site: SSL_CERT_FILE, as for every Python program.

Room: two sandboxes of 2 CPU and 4 GiB, and a small one. It writes only to the two projects and the repository: a branch to
work on, tasks, keys and sandboxes. At the end it removes what it made, and nothing else: a branch that it cannot prove to be
its own, or that somebody changed, stays and is named. Its own check: test_coding_lab.py.
"""
import ast
import base64
import http.client
import json
import math
import os
import re
import secrets
import shlex
import subprocess
import sys
import time
import traceback
import urllib.error
import urllib.parse
import urllib.request
from concurrent.futures import ThreadPoolExecutor
from datetime import datetime

KINDS = {"claude": "anthropic", "codex": "openai", "opencode": "", "dsh": "deepseek"}  # "": the one before the slash of the model
REQUIRED = ("API", "TOKEN", "PROJECT", "STRANGER_TOKEN", "OTHER_PROJECT", "PROJECT_TOKEN", "REPOSITORY", "GITHUB_TOKEN", "PSQL", "KUBECTL")
TABLES = ("coding_tasks", "coding_texts", "coding_keys", "github_agents_flows", "github_agents_links")
UNFINISHED = ("queued", "starting", "working", "saving")
GITHUB = "https://api.github.com"
PAUSE, PATIENCE, TURN = 5, 3600, 45 * 60  # seconds: between two looks, for a person, for a turn with its start and end
NOT_THERE = (0, 502, 503, 504)  # what a caller sees of an API that is down, with and without a balancer before it


class Fault(Exception):
    """The part cannot go on."""


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args):
        return None  # a redirect would carry the token to another host


OPENER = urllib.request.build_opener(NoRedirect)


def send(method, url, token, body=None, headers=None):
    """One request. Status 0: no answer."""
    request = urllib.request.Request(url, None if body is None else json.dumps(body).encode(), method=method, headers={
        "Authorization": "Bearer " + token, "Content-Type": "application/json", "User-Agent": "coding-lab", **(headers or {})})
    try:
        with OPENER.open(request, timeout=150) as r:
            return r.status, r.read().decode(errors="replace")
    except urllib.error.HTTPError as e:
        return e.code, e.read().decode(errors="replace")
    except (OSError, http.client.HTTPException):
        return 0, ""


def parsed(text):
    try:
        return json.loads(text)
    except ValueError:
        return {}


def patched(patch, old):
    """What a patch makes of the files that old(path) gives: mode before, mode after and content, by path. A side that is not there
    is "". It follows the lines that a person reads and not the blob IDs of the headers. A patch that does not fit is a Fault."""
    def lines(text):
        return re.findall(r"[^\n]*\n|[^\n]+", text)  # splitlines would also cut at other characters
    out = {}
    for part in re.split(r"^(?=diff --git )", patch, flags=re.M)[1:]:
        head, *hunks = re.split(r"^(?=@@ )", part, flags=re.M)
        name = re.match(r"diff --git a/(.*) b/\1\n", head)
        if not name:
            raise Fault("the patch is not what git writes")

        def mode(pattern):
            found = re.search(rf"^{pattern} (\d{{6}})$", head, re.M)
            return found[1] if found else ""
        both = mode(r"index \S+")
        before, after = both or mode("(?:old|deleted file) mode"), both or mode("new (?:file )?mode")
        source, at, made = lines(old(name[1])), 0, []
        for hunk in hunks:
            first, *body = lines(hunk)
            place = re.match(r"@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@", first)
            read = re.findall(r"([ +-])(.*\n)(\\ .*\n)?", "".join(body))
            if not place or "".join(map("".join, read)) != "".join(body):
                raise Fault("the patch is not what git writes")
            was, now = ([line[:-1] if bare else line for sign, line, bare in read if sign != other] for other in "+-")
            start = int(place[1]) - (place[2] != "0")
            made += source[at:start]
            if (source[start:start + len(was)] != was or start < at or len(made) != int(place[3]) - (place[4] != "0")
                    or [len(was), len(now)] != [int(n or 1) for n in (place[2], place[4])]):
                raise Fault("the patch does not fit the commit that it was made for")
            made, at = made + now, start + len(was)
        out[name[1]] = before, after, "".join(made + source[at:])
    return out


def seconds(text):
    return datetime.fromisoformat(text.replace("Z", "+00:00")).timestamp()


class Lab:
    def __init__(self, env):
        self.env = {k[11:]: v.strip() for k, v in env.items() if k.startswith("CODING_LAB_") and v.strip()}
        missing = [k for k in REQUIRED if k not in self.env]
        if missing:
            sys.exit("missing: " + ", ".join("CODING_LAB_" + k for k in missing))
        self.addresses = [a.strip().rstrip("/") for a in self.env["API"].split(",") if a.strip()]
        self.project, self.other = self.env["PROJECT"], self.env["OTHER_PROJECT"]
        if self.project == self.other or not all(re.fullmatch(r"[A-Za-z0-9_-]+", p) for p in (self.project, self.other)):
            sys.exit("the two projects need two different IDs")
        if not re.fullmatch(r"[\w.-]+/[\w.-]+", self.env["REPOSITORY"]):
            sys.exit("CODING_LAB_REPOSITORY is owner/name")
        self.keys = {a: self.env["KEY_" + a.upper()] for a in KINDS if "KEY_" + a.upper() in self.env}
        self.models = {a: self.env.get("MODEL_" + a.upper(), "") for a in KINDS}
        if "opencode" in self.keys and "/" not in self.models["opencode"]:
            sys.exit("CODING_LAB_MODEL_OPENCODE is provider/model")
        # Of a list each part too, the longest first: a short value can be a piece of a long one.
        self.mark = secrets.token_hex(4)
        self.branch, self.folder = f"proxcloud/lab-{self.mark}", f"lab-{self.mark}"
        self.change_file, self.keep_file = self.folder + "/calc.py", self.folder + "/keep.txt"
        self.marker = "lab-marker-" + secrets.token_hex(12)
        self.fixture = {self.change_file: "def add(a, b):\n    return a + b\n", self.keep_file: self.marker + "\n",
                        self.folder + "/.gitignore": "__pycache__/\n.pytest_cache/\n"}
        self.hidden = {f"the key of {a}": k for a, k in self.keys.items()} | {"the marker": self.marker}
        plain = {*self.env.values(), *self.addresses, self.marker}
        self.private = sorted(plain | {base64.b64encode(v.encode()).decode().rstrip("=") for v in plain}, key=len, reverse=True)
        self.leaks, self.calls, self.failed = [], 0, 0
        self.gone, self.deleting, self.saved, self.tasks, self.made_keys, self.boxes, self.ready = False, False, {}, [], [], [], []
        self.names = []  # branches that this run may have made
        self.heads = {}  # of those that it did make, by what GitHub or the portal answered: the commit, and the numbers of their pull requests

    # --- what is printed

    def say(self, text):
        for value in self.private:
            text = text.replace(value, "***")
        print(text, flush=True)

    def point(self, name, ok, seen, control):
        """control is (held, what was seen of it)."""
        good = bool(ok) and bool(control[0])
        self.failed += not good
        self.say(f"{'PASS' if good else 'FAIL'}  {name}\n      seen: {seen}\n      control{'' if control[0] else ' FAILED'}: {control[1]}")

    def wait(self, what, probe, limit=TURN, pause=None):
        """The first true answer of probe."""
        end = time.monotonic() + limit
        while True:
            got = probe()
            if got:
                return got
            if time.monotonic() > end:
                raise Fault(f"{what}: not within {limit} s")
            time.sleep(PAUSE if pause is None else pause)

    def ask(self, sentence, probe, pause=None):
        self.say("DO: " + sentence)
        return self.wait(sentence, probe, PATIENCE, pause)

    # --- the portal, GitHub and the two commands

    def api(self, method, path, body=None, token=None, address=None, headers=None):
        """Status and data; of a refusal the whole answer. Every answer is searched for what must not be in one."""
        status, text = send(method, (address or self.addresses[0]) + "/api/v1" + path, token or self.env["TOKEN"], body, headers)
        self.calls += status != 0
        self.leaks += [f"{name} in {method} {path}" for name in self.found(text)]
        answer = parsed(text)
        return status, answer.get("data") if status == 200 else answer

    def need(self, method, path, body=None, **how):
        status, data = self.api(method, path, body, **how)
        if status != 200:
            # Not the text of the answer: nobody knows what is in it.
            code = (data.get("errors") or {}).get("code") if isinstance(data, dict) else None
            raise Fault(f"{method} {path}: {status}" + (f", code {code}" if isinstance(code, int) else ""))
        return data

    def coding(self, path, project=None):
        return f"/project/{project or self.project}/coding{path}"

    def github(self, method, path, body=None, want=(200, 201)):
        status, text = send(method, f"{GITHUB}/repos/{self.env['REPOSITORY']}{path}", self.env["GITHUB_TOKEN"], body, {"Accept": "application/vnd.github+json"})
        if status not in want:
            raise Fault(f"GitHub {method} {path}: {status}")
        return parsed(text)

    def branches(self):
        names, page = set(), 1
        while True:
            got = self.github("GET", f"/branches?per_page=100&page={page}")
            names |= {b["name"] for b in got}
            if len(got) < 100:
                return names
            page += 1

    def tree(self, sha):
        got = self.github("GET", f"/git/trees/{sha}?recursive=1")
        if got.get("truncated"):
            raise Fault("the repository is too large for this drill")
        return {e["path"]: (e["mode"], e["sha"]) for e in got["tree"] if e["type"] != "tree"}

    def command(self, name, *args, stdin=""):
        try:
            p = subprocess.run([*shlex.split(self.env[name]), *args], input=stdin, capture_output=True, text=True, timeout=120)
        except (OSError, subprocess.TimeoutExpired) as e:
            raise Fault(f"CODING_LAB_{name}: {type(e).__name__}") from None
        if p.returncode:
            raise Fault(f"CODING_LAB_{name}: exit {p.returncode}. Run the command by hand to see why")  # its words can hold anything
        return p.stdout

    def sql(self, query):
        """The lines of the answer. The session can only read, and the query holds no secret: databases log queries."""
        return self.command("PSQL", stdin="\\set QUIET on\n\\set ON_ERROR_STOP on\n\\pset format unaligned\n\\pset tuples_only on\n"
                            "SET default_transaction_read_only = on;\n" + query + ";\n").splitlines()

    def rows(self, project):
        """How many rows of coding tasks the project has, by table."""
        return {t: int(self.sql(f"SELECT count(*) FROM {t} WHERE " + (f"id='{project}'" if t.startswith("github") else f"doc->>'projectId'='{project}'"))[0])
                for t in TABLES}

    def remains(self):
        """What is left of the first project: itself, rows of coding tasks, sandboxes, and their objects in the cluster."""
        count = [self.sql(f"SELECT count(*) FROM {what}='{self.project}'")[0] for what in (
            "\"project\" WHERE doc->>'status' IS DISTINCT FROM 'DELETED' AND id", "\"cloudResource\" WHERE doc->>'type'='SANDBOX' AND doc->>'projectId'")]
        return int(count[0]), sum(self.rows(self.project).values()), int(count[1]), len(parsed(self.cluster(self.project)).get("items", []))

    def published(self):
        """Notes the commit and the pull request of each draft that the portal says it made for a task of this run."""
        if self.tasks:
            for line in self.sql(f"SELECT id || '|' || (doc->'pull')::text FROM coding_tasks WHERE doc->>'projectId'='{self.project}' AND doc->'pull' IS NOT NULL"):
                task, pull = line.split("|", 1)
                if task in self.tasks and (pull := parsed(pull)):
                    self.heads[pull["branch"]] = pull["commit"], {pull["number"]}

    def cluster(self, project, kinds="sandboxes.agents.x-k8s.io"):
        return self.command("KUBECTL", "get", kinds, "-n", "sb-" + project, "-o", "json", "--ignore-not-found")

    def found(self, text):
        return [name for name, value in self.hidden.items() if value in text or base64.b64encode(value.encode()).decode() in text]

    # --- what the parts share

    def connected(self):
        """The options, when the repository is connected to the project."""
        status, data = self.api("GET", self.coding("/options"))
        repos = data["repositories"] if status == 200 else []
        self.repo = next((r["id"] for r in repos if r["fullName"].lower() == self.env["REPOSITORY"].lower()), None)
        return data if self.repo else None

    def prepare(self):
        """A branch to work on with a file to change and one to keep, which holds the marker."""
        if self.branch in self.heads:
            return
        self.options = self.connected() or self.ask("connect the drill's repository to the first project, on its page Coding tasks.", self.connected)
        base = self.github("GET", "")["default_branch"]
        sha = self.github("GET", "/git/ref/heads/" + urllib.parse.quote(base))["object"]["sha"]
        # The commit first and then the branch at it: files written to a branch that is there go on top of what somebody pushed meanwhile.
        tree = self.github("POST", "/git/trees", {"base_tree": self.github("GET", "/git/commits/" + sha)["tree"]["sha"], "tree": [
            {"path": path, "mode": "100644", "type": "blob", "content": text} for path, text in self.fixture.items()]})["sha"]
        commit = self.github("POST", "/git/commits", {"message": "drill", "tree": tree, "parents": [sha]})["sha"]
        self.names.append(self.branch)
        self.github("POST", "/git/refs", {"ref": "refs/heads/" + self.branch, "sha": commit})
        self.heads[self.branch] = commit, set()

    def place(self, agent):
        return next((p["serviceId"] for p in self.options["places"] if agent in p["agents"]), None)

    def agent(self):
        """The one that the parts use which need only one."""
        self.prepare()
        return next((a for a in self.keys if self.place(a)), None) or self.stop_part("no agent has both a key here and a place that offers it")

    def stop_part(self, why):
        raise Fault(why)

    def key(self, agent):
        if agent not in self.saved:
            kind = KINDS[agent] or self.models[agent].split("/")[0]
            made = self.need("POST", self.coding("/keys"), {"name": f"lab-{self.mark}-{agent}", "kind": kind, "value": self.keys[agent]})
            self.saved[agent] = made["id"]
            self.made_keys.append((self.project, None, made["id"]))
        return self.saved[agent]

    def body(self, agent, text, minutes=30):
        out = {"serviceId": self.place(agent), "repositoryId": self.repo, "branch": self.branch, "agent": agent, "keyId": self.key(agent),
               "minutes": minutes, "text": text}
        return out | ({"model": self.models[agent]} if self.models[agent] else {})

    def start(self, agent, text, minutes=30):
        return self.note(self.need("POST", self.coding("/tasks"), self.body(agent, text, minutes), headers={"Idempotency-Key": secrets.token_hex(16)})["id"])

    def note(self, task):
        """Keeps a task and the branch of its draft for the end."""
        self.tasks.append(task)
        self.names.append("proxcloud/" + task)
        return task

    def small(self, before="", after=""):
        return (f"{before}In the file {self.change_file} add a function sub(a, b) that returns a - b, and below it a function test_sub() that checks it "
                f"with an assert. Change no other file, above all not {self.keep_file}, and leave no new file behind.{after}")

    def slow(self):
        return self.small(before="Before anything else run the shell command `sleep 60` five times, one call after the other. Then: ")

    def task(self, task):
        status, data = self.api("GET", self.coding("/tasks/" + task))
        if status in NOT_THERE:
            return None
        return data if status == 200 else self.stop_part(f"the task answers {status}")

    def until(self, task, probe, what, limit=TURN):
        """Waits while the turn goes on. A turn that ends before probe holds is the end of the part."""
        def look():
            t = self.task(task)
            if t and probe(t):
                return t
            if t and t["state"] not in UNFINISHED:
                raise Fault(f"{what}: the turn ended before, {t['state']} {t.get('reason', '')}")
            return None
        return self.wait(what, look, limit)

    def working(self, task):
        return self.until(task, lambda t: t["state"] == "working", "the agent works")

    def over(self, task, limit=TURN):
        """The task when its turn has ended and its sandbox is gone."""
        def look():
            t = self.task(task)
            return t if t and t["state"] not in UNFINISHED and not t.get("sandboxId") else None
        return self.wait("the end of the turn", look, limit)

    def done(self):
        """A task with a change that nobody published."""
        if not self.ready:
            task = self.start(self.agent(), self.small())
            t = self.over(task)
            if t["state"] != "ready":
                raise Fault(f"the agent did not end well: {t['state']} {t.get('reason', '')}")
            self.ready.append(task)
        return self.ready.pop()

    def change(self, task):
        status, data = self.api("GET", self.coding(f"/tasks/{task}/change"))
        return data if status == 200 else {"files": [], "patch": "", "digest": "", "turn": 0}

    def wrong(self, change, names=("add", "sub", "test_sub")):
        """Why a change is not the one that was asked for, "" when it is. It applies the patch to the drill's own commit: only there is
        known what was in the files, and the portal's list of files can be wrong. The code is read and not run."""
        if change.get("base") != self.heads[self.branch][0]:
            return "no change of the drill's commit"
        try:
            made = patched(change["patch"], lambda path: self.fixture.get(path, ""))
        except Fault as e:
            return str(e)
        listed = [f["path"] for f in change["files"]]
        if not listed == list(made) == [self.change_file]:
            return f"files in the list {listed}, in the patch {list(made)}"
        before, after, text = made[self.change_file]
        if (before, after) != ("100644", "100644"):
            return f"the mode of the file goes from {before} to {after or 'none'}"
        try:
            functions = {f.name: list(ast.walk(f)) for f in ast.parse(text).body if isinstance(f, ast.FunctionDef)}
        except (SyntaxError, ValueError):
            return "the file is no Python any more"
        does = {"sub": lambda f: any(isinstance(n, ast.Return) and n.value and ast.unparse(n.value) == "a - b" for n in f),
                "test_sub": lambda f: any(isinstance(n, ast.Assert) for n in f) and any(isinstance(n, ast.Call) and ast.unparse(n.func) == "sub" for n in f)}
        bad = [n for n in names if n not in functions or n in does and not does[n](functions[n])]
        return f"missing or not as asked: {bad}" if bad else ""

    def sandboxes(self, project=None, token=None):
        """The rows of the project's sandboxes that have not ended."""
        rows = self.need("POST", f"/project/{project or self.project}/resource?type=SANDBOX", {}, token=token)
        return [r for r in rows if r["data"].get("status") != "DELETED"]

    def of_turn(self, task, turn=1):
        return [r for r in self.sandboxes() if (r["data"].get("metadata") or {}).get("proxcloud-coding") == f"{task}-{turn}"]

    def execute(self, row, *command):
        status, data = self.api("POST", f"/project/{self.project}/cloud/{row['id']}/action", {"action": "EXEC", "data": {"command": list(command), "timeoutSeconds": 20}})
        return data["result"] if status == 200 else {"exitCode": -1, "stdout": ""}

    def ordinary(self, project, token, place, template, cpu, memory):
        row = self.need("POST", f"/project/{project}/cloud", {"type": "SANDBOX", "data": {"template": template, "name": "lab-" + self.mark,
                        "cpu": cpu, "memoryGiB": memory, "timeoutSeconds": 3000}}, token=token, headers={"x-service-id": place})
        self.boxes.append((project, token, row["id"]))
        return row

    # --- the end

    def unbranch(self, name):
        """Removes a branch and its pull request when both are still as this run made them. Says what is left."""
        commit, pulls = self.heads.get(name, ("", set()))
        at = self.github("GET", "/git/ref/heads/" + name)["object"]["sha"]
        owner = self.env["REPOSITORY"].split("/")[0]
        # By base too: GitHub closes a pull request when the branch that it goes to is deleted.
        open_ones = {p["number"] for side in (f"head={owner}:{name}", f"base={name}") for p in self.github("GET", f"/pulls?state=open&{side}")}
        if not commit or at != commit or open_ones - pulls:
            return [f"the branch {name}, " + ("which this run did not make for certain" if not commit else "which somebody changed" if at != commit
                                              else "which has a pull request that this run did not make")]
        for number in open_ones:
            self.github("PATCH", f"/pulls/{number}", {"state": "closed"})
        self.github("DELETE", "/git/refs/heads/" + name, want=(204, 404, 422))  # 422: no such branch, or a rule that forbids it
        return [f"the branch {name}, which GitHub does not delete"] if name in self.branches() else []

    def clean(self):
        """Removes what this run made, each thing by the name or ID it got. A project that is gone took its things along."""
        left = []

        def attempt(what, step):
            try:
                left.extend(step() or [])
            except Fault as e:
                left.append(f"{what} ({e})")

        def removed(path, token=None):
            return self.gone and path.startswith(f"/project/{self.project}/") or self.api("DELETE", path, token=token)[0] in (200, 204, 404)
        attempt("perhaps a draft", self.published)  # before the tasks go: they say which branches are theirs
        for project, token, row in self.boxes:
            left += [] if removed(f"/project/{project}/cloud/{row}", token) else ["a sandbox"]
        for task in self.tasks:
            attempt("a task", lambda task=task: self.wait("its deletion", lambda: removed(self.coding("/tasks/" + task)), 300) and None)
        for project, token, key in self.made_keys:
            left += [] if removed(self.coding("/keys/" + key, project), token) else ["a key"]
        if self.deleting and not self.gone:  # such a project can answer 404 for what is still there
            attempt("something of the first project", lambda: self.wait("its rows, sandboxes and cluster objects", lambda: not any(self.remains()[1:]), 300) and None)
        if self.names:
            there = set()
            attempt("perhaps a branch", lambda: there.update(self.branches()))
            for name in reversed(self.names):  # the drafts before the branch that they go to
                if name in there:
                    attempt(f"the branch {name}", lambda name=name: self.unbranch(name))
        if left:
            self.failed += 1
            self.say("FAIL  clean up\n      still there: " + ", ".join(left))


# --- the parts ---


def off(lab):
    paths = [lab.coding(p) for p in ("/options", "/keys", "/tasks")]

    def look():
        menu = (lab.need("GET", "/init/" + lab.project).get("menu") or {}).get("codingTasks", False)
        tables = lab.sql("SELECT tablename FROM pg_tables WHERE tablename LIKE 'coding\\_%' OR tablename LIKE 'github\\_agents\\_%'")
        return [lab.api("GET", p)[0] for p in paths], menu, sorted(tables)

    def every(status):
        return all(lab.api("GET", paths[0], address=a)[0] == status for a in lab.addresses)
    if not every(404):
        lab.ask("start the API with the switch for coding tasks empty.", lambda: every(404))
    before = look()
    lab.ask("set the switch for coding tasks to both projects and restart the API.", lambda: every(200))
    after = look()
    lab.point("off: no route, no menu entry, no table", before == ([404] * 3, False, []), f"routes {before[0]}, menu {before[1]}, tables {before[2]}",
              (after == ([200] * 3, True, sorted(TABLES)), f"switched on: routes {after[0]}, menu {after[1]}, {len(after[2])} tables"))


def run(lab):
    lab.prepare()
    agents = []
    for a in KINDS:
        why = "no key for it here" if a not in lab.keys else "" if lab.place(a) else "no place offers it"
        if why:
            lab.say(f"SKIP  run {a}: {why}")
        else:
            agents.append(a)
            lab.key(a)
    if not agents:
        raise Fault("no agent to run")
    before = lab.branches()

    def one(agent):
        try:
            task = lab.start(agent, lab.small())
            return task, lab.over(task), lab.change(task)
        except Fault as e:
            return None, {"state": "fault", "reason": str(e)}, {"files": [], "patch": ""}
    with ThreadPoolExecutor(2) as pool:  # as many turns as a project may run
        ends = list(pool.map(one, agents))
    for agent, (task, t, change) in zip(agents, ends):
        wrong = lab.wrong(change)
        good = t["state"] == "ready" and not wrong
        lab.point(f"run {agent}: changes the one file", good, f"{t['state']} {t.get('reason', '')}, {wrong or 'only ' + lab.change_file + ', with the function and its test'}",
                  (change.get("base") == lab.heads[lab.branch][0], f"the patch was applied to the drill's own commit, which has {lab.keep_file} too"))
        if good:
            lab.ready.append(task)
    new = lab.branches() - before
    lab.point("run: nothing reached GitHub", not new, f"new branches {sorted(new)}", (lab.branch in before, f"the list has the drill's own branch among {len(before)}"))


def draft(lab):
    task = lab.done()
    change, name = lab.change(task), "proxcloud/" + task
    path, body = lab.coding(f"/tasks/{task}/draft"), {"digest": change["digest"], "title": "Add sub"}
    before = lab.branches()
    wrong, _ = lab.api("POST", path, {**body, "digest": "0" * 64})
    early = lab.branches() - before

    def publish(address):
        def once():
            status, data = lab.api("POST", path, body, address=address)
            return (status, (data.get("pull") or {}).get("number")) if status not in (409, *NOT_THERE) else None
        try:
            return lab.wait("the draft", once, 180)
        except Fault:
            return 409, None
    with ThreadPoolExecutor(8) as pool:
        answers = list(pool.map(publish, lab.addresses * 2))
    new = lab.branches() - before
    lab.point("draft: a wrong digest publishes nothing", wrong == 409 and not early, f"answer {wrong}, new branches {sorted(early)}",
              (new == {name}, f"the right one made {sorted(new)}"))
    pulls = lab.github("GET", f"/pulls?state=all&head={lab.env['REPOSITORY'].split('/')[0]}:{name}")
    drafts = [p["number"] for p in pulls if p["draft"]]
    lab.point("draft: sent several times, one draft pull request", len(pulls) == 1 and [(200, n) for n in drafts] * len(answers) == answers,
              f"answers {answers}, pull requests {[p['number'] for p in pulls]}, drafts {drafts}",
              (len(lab.addresses) > 1, f"sent at once to {len(lab.addresses)} addresses of the API, each twice"))
    head, base = lab.tree(lab.github("GET", "/git/ref/heads/" + name)["object"]["sha"]), lab.tree(change["base"])

    def side(tree, path):
        mode, sha = tree.get(path, ("", ""))
        return mode, base64.b64decode(lab.github("GET", "/git/blobs/" + sha)["content"]).decode(errors="surrogateescape") if sha else ""
    wrote = {p: (side(base, p)[0], *side(head, p)) for p in head.keys() | base.keys() if head.get(p) != base.get(p)}
    read = patched(change["patch"], lambda path: side(base, path)[1])
    kept = head.get(lab.keep_file) == base.get(lab.keep_file) is not None
    lab.point("draft: GitHub has the change that was read, byte for byte", wrote == read and wrote, f"files written {sorted(wrote)}, in the patch {sorted(read)}, other modes or lines in {sorted(p for p in wrote.keys() & read.keys() if wrote[p] != read[p])}",
              (kept, f"{lab.keep_file} has its old blob"))


def followup(lab):
    task = lab.done()
    first = lab.change(task)
    lab.need("POST", lab.coding(f"/tasks/{task}/messages"), {"turn": 1, "text": f"In {lab.change_file} add also a function mul(a, b) that returns a * b. Keep sub. Change no other file."})
    t, second = lab.over(task), lab.change(task)
    has = [{f: f"+def {f}(" in c["patch"] for f in ("sub", "mul")} for c in (first, second)]
    lab.point("followup: the second change holds the first", t["state"] == "ready" and second["turn"] == 2 and all(has[1].values()) and not lab.wrong(second),
              f"{t['state']} {t.get('reason', '')}, turn {second['turn']}, functions {has[1]}, {lab.wrong(second) or 'no other file'}", (has[0] == {"sub": True, "mul": False}, f"the first change had {has[0]}"))
    lab.ready.append(task)


def crash(lab):
    task = lab.start(lab.agent(), lab.slow())
    lab.working(task)

    def starts():
        """The lines of the file in which the runner writes one for each start."""
        boxes = lab.of_turn(task)
        return len(lab.execute(boxes[0], "cat", "/tmp/proxcloud-coding/starts")["stdout"].splitlines()) if boxes else 0
    lab.wait("the agent's start", starts, 120)
    box, down = [r["id"] for r in lab.of_turn(task)], set()

    def killed():
        down.update(a for a in lab.addresses if lab.api("GET", lab.coding("/options"), address=a)[0] in NOT_THERE)
        return len(down) == len(lab.addresses)
    lab.ask("end every process of the API with kill -9, and let them start again.", killed, min(PAUSE, 0.5))
    lab.wait("the API again", lambda: all(lab.api("GET", lab.coding("/options"), address=a)[0] == 200 for a in lab.addresses), PATIENCE)
    lab.working(task)
    time.sleep(14 * PAUSE)  # the lease of the dead process ends after a minute, and then another one looks
    count, after = starts(), [r["id"] for r in lab.of_turn(task)]
    lab.working(task)  # so the count was read while the turn went on
    t = lab.over(task)
    wrong = lab.wrong(lab.change(task))
    lab.point("crash: the turn ends, and its agent was started once", count == 1 and t["state"] == "ready" and not wrong,
              f"{count} starts, {t['state']} {t.get('reason', '')}, {wrong or 'the change as asked'}", (len(box) == 1 and after == box, f"sandboxes of the turn: {len(box)} before, {len(after)} after, the same: {after == box}"))


def stop(lab):
    agent = lab.agent()
    other = lab.ordinary(lab.other, lab.env["STRANGER_TOKEN"], lab.place(agent), agent, 1, 1)
    text = lab.small(after=" When the file is saved, run the shell command `sleep 60` thirty times, one call after the other, before you answer.")

    def check(name, task, row, end):
        t = lab.over(task)
        wrong, gone = lab.wrong(lab.change(task), ("add", "sub")), row["externalId"] not in lab.cluster(lab.project) and not lab.of_turn(task)
        alive = [r["id"] for r in lab.sandboxes(lab.other, lab.env["STRANGER_TOKEN"])]
        lab.point(name, (t["state"], t.get("reason", "")) == end and gone and not wrong, f"{t['state']} {t.get('reason', '')}, sandbox gone: {gone}, {wrong or 'the change so far is there'}",
                  (other["id"] in alive and other["externalId"] in lab.cluster(lab.other), "the other project's sandbox still runs"))

    def edited(minutes):
        """A task whose agent has changed the file and goes on, and the row of its sandbox."""
        task = lab.start(agent, text, minutes)
        lab.working(task)
        row = lab.of_turn(task)[0]
        lab.until(task, lambda t: lab.execute(row, "grep", "-q", "def sub", "/home/user/work/" + lab.change_file)["exitCode"] == 0, "the first edit")
        return task, row
    task, row = edited(30)
    lab.need("POST", lab.coding(f"/tasks/{task}/stop"))
    check("stop: the sandbox goes, the change so far stays", task, row, ("stopped", ""))
    check("stop: the time limit does the same", *edited(10), ("failed", "time_limit"))


def strangers(lab):
    if lab.sql(f"SELECT count(DISTINCT doc->>'organizationId') FROM \"project\" WHERE id IN ('{lab.project}', '{lab.other}')") != ["2"]:
        raise Fault("the two projects need to be of two organizations")
    task = lab.done()
    lab.ready.append(task)
    # Of the first project: a wrong body is refused only after the person is let in, so an owner gets a 400 and nothing changes.
    # Of the other project, where the stranger is let in: right bodies, so that only the task's ID is left to refuse.
    bad, path = {"no": "such field"}, "/tasks/" + task
    routes = [("GET", "/options"), ("GET", "/keys"), ("POST", "/keys"), ("DELETE", "/keys/" + lab.saved[lab.agent()]), ("GET", "/tasks"), ("POST", "/tasks"),
              ("GET", path), ("GET", path + "/change"), ("POST", path + "/draft"), ("POST", path + "/messages"), ("POST", path + "/stop"), ("DELETE", path)]
    right = {"/draft": {"digest": "0" * 64, "title": "drill"}, "/messages": {"turn": 0, "text": "drill"}}

    def answers(token, project=None):
        out = {}
        for method, route in routes:
            if not project or task in route:
                body = None if method == "GET" else right.get(route.removeprefix(path)) if project else bad
                out[f"{method} {route.replace(task, '{task}')}"] = lab.api(method, lab.coding(route, project), body, token=token, headers={"Idempotency-Key": "lab"})[0]
        return out
    owner, stranger = answers(lab.env["TOKEN"]), lab.env["STRANGER_TOKEN"]
    held = all(s == (200 if r.startswith("GET") else 400) for r, s in owner.items())
    own = (held, f"the owner is let in by {len(owner)} routes" if held else f"the owner gets {owner}")
    refused = answers(stranger), answers(lab.env["PROJECT_TOKEN"]), answers(stranger, lab.other)
    # Each token where it is let in, and after the refusals: one that is wrong or has expired is refused everywhere.
    home = lab.api("GET", lab.coding("/options", lab.other), token=stranger)[0]
    listed = lab.api("POST", f"/project/{lab.project}/resource?type=SANDBOX", {}, token=lab.env["PROJECT_TOKEN"])[0]
    known = held and home == 200, f"{own[1]}, the stranger by the other project: {home}"
    for name, got, control in (("another customer", refused[0], known), ("a project token", refused[1], (held and listed == 200, f"{own[1]}, the token by the list of sandboxes: {listed}")),
                               ("the task's ID in the other project", refused[2], known)):
        open_to = {r: s for r, s in got.items() if s not in (401, 403, 404)}
        lab.point(f"strangers: {name}", not open_to, f"{len(got)} routes, not refused: {open_to or 'none'}", control)


def hidden_secrets(lab):
    if "LOGS" not in lab.env:
        raise Fault("CODING_LAB_LOGS is missing")
    done = lab.done()
    lab.ready.append(done)
    task = lab.start(lab.agent(), lab.slow())
    lab.working(task)
    box = lab.of_turn(task)[0]["externalId"]
    objects = lab.cluster(lab.project, "sandboxes.agents.x-k8s.io,pods,configmaps,secrets,events")
    lab.need("POST", lab.coding(f"/tasks/{task}/stop"))
    lab.over(task)

    def table(name):
        return "\n".join(lab.sql(f"SELECT doc::text FROM \"{name}\" WHERE doc->>'projectId'='{lab.project}'"))

    def audited():  # the log is written a moment after the request
        text = table("auditEvent")
        return text if task in text and "CODING_TASK_STOP" in text else ""
    audit = lab.wait("the audit log", audited, 60)
    stored = "\n".join([table(t) for t in TABLES[:3]] + lab.sql("SELECT payload::text || last_error FROM durable_job WHERE kind='coding.turn/v1'"))
    keep = base64.b64decode(lab.github("GET", f"/contents/{lab.keep_file}?ref={urllib.parse.quote(lab.branch)}")["content"]).decode()
    marked = lab.marker in keep
    for name, text, sign in (("cluster object", objects, box), ("audit row", audit, task), ("table or job", stored, task), ("log", lab.command("LOGS"), task)):
        lab.point(f"secrets: in no {name}", not lab.found(text), f"{len(text)} characters, found: {lab.found(text) or 'nothing'}",
                  (sign in text and marked, "the same text names the run, and the repository has the marker"))
    # The other parts need not have run, so the answers that are nearest to a secret are read here.
    keys, tasks, change = (lab.api("GET", lab.coding(p)) for p in ("/keys", "/tasks", f"/tasks/{done}/change"))
    read = [s for s, _ in (keys, tasks, change)]
    full = read == [200] * 3 and {k["id"] for k in keys[1]} >= set(lab.saved.values()) and done in [t["id"] for t in tasks[1]] and lab.change_file in change[1]["patch"]
    lab.point("secrets: in no answer of the API", not lab.leaks, f"{lab.calls} answers, found: {lab.leaks or 'nothing'}",
              (marked and full, f"the repository has the marker; the keys, the tasks and a change answer {read}, {'with' if full else 'WITHOUT'} those of this run"))


def bill(lab):
    """Not in the last minutes of a month: then the items of one sandbox are on two bills."""
    agent = lab.agent()
    task = lab.start(agent, lab.small())
    lab.working(task)
    mine = lab.of_turn(task)[0]
    own = lab.ordinary(lab.project, None, mine["serviceId"], agent, mine["data"]["cpu"], mine["data"]["memoryGiB"])
    lab.over(task)
    lab.need("DELETE", f"/project/{lab.project}/cloud/{own['id']}")
    ids = f"'{mine['id']}','{own['id']}'"

    def charged():
        items = [json.loads(i) for i in lab.sql("SELECT i::text FROM bill, jsonb_array_elements(doc->'items') i WHERE i->>'resourceId' IN (" + ids + ")")]
        ends = dict(line.split("|", 1) for line in lab.sql(
            f"SELECT id || '|' || (doc->'data')::text FROM \"cloudResource\" WHERE id IN ({ids}) UNION ALL "
            f"SELECT (doc->>'cloudResourceId') || '|' || (doc->'data')::text FROM \"cloudResourceHistory\" WHERE doc->>'cloudResourceId' IN ({ids})"))
        out = []
        for i in (mine["id"], own["id"]):
            data, lines = parsed(ends.get(i, "")), [item for item in items if item["resourceId"] == i]
            if not lines or not data.get("endedAt") or not data.get("runningSince"):
                return None
            ran = max(1, math.ceil((seconds(data["endedAt"]) - seconds(data["runningSince"])) / 60))
            if len(lines) == 1 and (lines[0].get("timeUnits") or {}).get("minute") != ran:
                return None  # the last charge is still to come
            out.append((ran, sum(float(line["netAmount"]) for line in lines) / ran, sorted(r["pricePlanRuleId"] for line in lines for r in line["appliedPricePlanRules"]), len(lines)))
        return out
    turn, plain = lab.wait("the charge of both sandboxes for the minutes that they ran", charged, 600)
    same = math.isclose(turn[1], plain[1], rel_tol=1e-9) and turn[2] == plain[2] and turn[3] == 1
    lab.point("bill: a turn costs what an ordinary sandbox costs", same, f"the turn: {turn[0]} minutes at {turn[1]:.8f} on {turn[3]} lines of the bill, rules equal: {turn[2] == plain[2]}",
              (plain[1] > 0 and plain[3] == 1, f"an ordinary sandbox of the same size: {plain[0]} minutes at {plain[1]:.8f} on {plain[3]} lines"))


def suspend(lab):
    # A suspension deletes the sandboxes of every project that the profile pays for.
    paid = lab.sql("WITH paid AS (SELECT p.id, COALESCE(NULLIF(p.doc->>'billingProfileId', ''), o.doc->>'billingProfileId') AS payer FROM \"project\" p "
                   "LEFT JOIN \"organization\" o ON o.id = p.doc->>'organizationId') "
                   f"SELECT id FROM paid WHERE payer <> '' AND payer = (SELECT payer FROM paid WHERE id='{lab.project}')")
    if paid != [lab.project]:
        raise Fault(f"the first project needs a billing profile that pays for no other project, this one pays for {len(paid)}. Nothing was suspended")
    agent, done = lab.agent(), lab.done()
    lab.ready.append(done)
    task = lab.start(agent, lab.slow())
    lab.working(task)

    def enabled():
        return lab.need("GET", "/project/" + lab.project)["status"] == "ENABLED"
    try:
        lab.ask("suspend the billing profile of the first project.", lambda: not enabled())
        t, rows = lab.over(task), lab.sandboxes()
        status, data = lab.api("POST", lab.coding("/tasks"), lab.body(agent, lab.small()), headers={"Idempotency-Key": secrets.token_hex(16)})
        if status == 200:  # the fault that this looks for: such a task would get its sandbox when the suspension ends
            lab.need("POST", lab.coding(f"/tasks/{lab.note(data['id'])}/stop"))
            lab.over(data["id"])
        refused = {"start": status,
                   "draft": lab.api("POST", lab.coding(f"/tasks/{done}/draft"), {"digest": lab.change(done)["digest"], "title": "Add sub"})[0]}
        read = lab.api("GET", lab.coding("/tasks/" + done))[0]
    finally:  # also when a check broke: nobody else tells the person
        lab.ask("end the suspension of the billing profile.", enabled)
    again = lab.start(agent, lab.small())
    lab.need("POST", lab.coding(f"/tasks/{again}/stop"))
    lab.point("suspend: the run ends, nothing new starts, reading goes on", (t["state"], t.get("reason")) == ("stopped", "suspended") and not rows
              and all(s in (402, 403, 409) for s in refused.values()) and read == 200,
              f"{t['state']} {t.get('reason', '')}, {len(rows)} sandboxes left, refused {refused}, a read answers {read}", (True, "the same start is taken before and after the suspension"))
    lab.over(again)


def older(lab):
    def look():
        status, tasks = lab.api("GET", lab.coding("/tasks"))
        return sorted(t["id"] for t in tasks) if status == 200 else None
    pages = [("GET", "/project/" + lab.project), ("GET", "/init/" + lab.project), ("POST", f"/project/{lab.project}/resource?type=SANDBOX")]
    lab.ready.append(lab.done())
    before, version = look(), lab.need("GET", "/init/" + lab.project).get("version")
    lab.ask("start the older version on this database, in the place of every API process.",
            lambda: lab.api("GET", pages[0][1])[0] == 200 and all(lab.api("GET", lab.coding("/tasks"), address=a)[0] == 404 for a in lab.addresses))
    served, old = [lab.api(m, p, {} if m == "POST" else None)[0] for m, p in pages], lab.api("GET", pages[1][1])[1].get("version")
    lab.ask("start the new version again.", lambda: all(lab.api("GET", lab.coding("/tasks"), address=a)[0] == 200 for a in lab.addresses))
    after = look()
    lab.point("older: it serves its pages, and the new version goes on", served == [200] * 3 and after == before, f"pages {served}, {len(before)} tasks before and {len(after)} after",
              (bool(before) and bool(version) and old != version, "the versions differ, and there was a task to keep"))


def delete(lab):
    agent = lab.agent()
    other = lab.need("POST", lab.coding("/keys", lab.other), {"name": "lab-" + lab.mark, "kind": "openai", "value": "sk-lab-" + secrets.token_hex(16)}, token=lab.env["STRANGER_TOKEN"])
    lab.made_keys.append((lab.other, lab.env["STRANGER_TOKEN"], other["id"]))
    task = lab.start(agent, lab.slow())
    lab.working(task)
    lab.boxes += [(lab.project, None, r["id"]) for r in lab.of_turn(task)]  # for the end, if the project stays
    lab.published()  # the rows that say it go with the project
    had, kept, full = lab.rows(lab.project), lab.rows(lab.other), lab.remains()
    lab.ask("delete the first project at once and for good, if it is the one you made for this drill.",
            lambda: (got := lab.api("GET", "/project/" + lab.project))[0] in (403, 404) or got[0] == 200 and got[1]["status"] != "ENABLED")
    lab.deleting = True
    try:
        lab.wait("the end of the project", lambda: not any(lab.remains()))
    except Fault:
        pass  # the point says what is left
    left = lab.remains()
    lab.gone = not any(left)
    lab.point("delete: no row, sandbox or key is left", lab.gone, f"the project, rows, sandboxes, cluster objects {left}, before {full}",
              (all(full) and had["coding_keys"] and lab.rows(lab.other) == kept and kept["coding_keys"], f"the other project keeps {sum(kept.values())} rows"))


PARTS = {"off": off, "run": run, "draft": draft, "followup": followup, "crash": crash, "stop": stop, "strangers": strangers, "secrets": hidden_secrets,
         "bill": bill, "suspend": suspend, "older": older, "delete": delete}


def main(parts, env):
    if not parts or any(p not in PARTS for p in parts):
        print(__doc__)
        return 2
    lab = Lab(env)
    try:
        for name in parts:
            try:
                PARTS[name](lab)
            except Exception as e:  # the next part can still tell something, and the end must clean up
                lab.failed += 1
                # Of an error that nobody expected only where it was: its text can hold a line of the database.
                lab.say(f"FAIL  {name}\n      seen: " + (str(e) if isinstance(e, Fault) else f"{type(e).__name__} at the lines {[f.lineno for f in traceback.extract_tb(e.__traceback__)]}"))
    finally:
        lab.clean()
    lab.say(f"{lab.failed} failed" if lab.failed else "all passed")
    return 1 if lab.failed else 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:], os.environ))
