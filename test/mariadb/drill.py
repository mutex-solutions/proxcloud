#!/usr/bin/env python3
"""The MariaDB drill: the database chart against the real mariadb-operator with its webhook, on a local cluster.

Three machines whose volumes cannot move (kind), the Cilium and the operator of the platform BOM, a RustFS store. Every
defect of DEFECTS is looked for on the first published chart (0.6.2) and on the chart of this tree; OPEN says on which it is
still expected. A defect that is gone fails the drill as well as a new one, so the pull request that repairs it takes it out
of OPEN. Then databases made on 0.6.2 and on 0.6.4 take the chart of this tree.

Not here: ArgoCD (helm does what its sync does: merge, prune, and stop at a refusal; the update goes wave by wave as there),
Proxmox storage, a load balancer.
By hand, before a lab run. Needs docker, kind, kubectl, helm and curl, about 12 GiB of memory and half an hour.

  python3 test/mariadb/drill.py               all of it, and the cluster is removed at the end
  python3 test/mariadb/drill.py up            the cluster only; then any of: single, three, delete, outage, repair, update, big; then down
  python3 test/mariadb/drill.py big           a backup and a restore of DRILL_GIB (4) that do not compress, measured against the
                                              chart's limits (not part of "all")

It works in a directory of its own below DRILL_DIR (or the temporary directory) and with a cluster whose name it makes up,
and removes these two only. Its own check is test/mariadb/test_drill.py.
"""
import base64
import concurrent.futures
import json
import os
import pathlib
import re
import secrets
import shutil
import subprocess
import sys
import tempfile
import time

ROOT = pathlib.Path(__file__).resolve().parents[2]
NAME = "proxcloud-mariadb-drill"
NODE = "kindest/node:v1.36.4@sha256:099e049362a1526b2db71494e1947aae99bd16290d7c895f2b7ea312e3cbfaed"
NS = "db"
BUCKET = "drill"
# The published charts a database can come from: the first one that went to a platform, and the last one before 0.7.0.
PUBLISHED = {
    "old": ("0.6.2", "4c9d533ec0d99d13ae34895b976b794695acf9f91b39c6d22ca09983635377fd"),
    "last": ("0.6.4", "a0b1fa326649ebffce13f005443e1cd2c8a8d893906883d74344a94cf3d751b8"),
}
KEY, SECRET = "drilldrill", "drilldrilldrill"

DEFECTS = {
    "D1": "a restored database does not come up",
    "D2": "from one to three instances the new ones miss the old rows",
    "D3": "from three to one instance while another one than the first takes the writes: no primary, and the newest rows can go",
    "D4": "a changed backup schedule is refused",
    "D5": "app has 20 connections at most, a customer's own user 10",
    "D6": "a new password does not work within 90 seconds",
    "D7": "a deleted database leaves its volumes",
    "D8": "binary logs never expire",
    "D9": "the staging copy of a backup has no limit",
    "D10": "a version upgrade leaves the system tables old",
    "D11": "the backup of one instance does not come up as three: it has no binary log position to start the replicas from",
    "D12": "a replica that needs a log the primary has no more stays without the new rows",
}
OPEN = {
    "old": set(DEFECTS),
    # D1, D6 and D7 are the portal's to repair, so a chart alone keeps them. With D1 the customer's console gets its
    # Restore button for MariaDB back (DatabaseBackups.tsx).
    # D2 and D3 are the operator's: the portal does not change the number of instances. D11 is open.
    "tree": {"D1", "D2", "D3", "D6", "D7", "D11"},
}

BOM = (ROOT / "deploy/platform/platform-bom.yaml").read_text()
OPERATOR = re.search(r'repo: "(https://helm\.mariadb\.com/mariadb-operator)", name: mariadb-operator, version: ([\d.]+), digest: "sha256:(\w+)"', BOM)
CILIUM = re.search(r'name: cilium, version: ([\d.]+), digest: "sha256:(\w+)"', BOM)
RUSTFS = re.search(r'^  rustfs: "([^"]+)"', BOM, re.M).group(1)
# The machines of the cluster need not reach a registry: the host pulls and hands over.
IMAGES = [f"ghcr.io/mariadb-operator/mariadb-operator:{OPERATOR[2]}", RUSTFS.partition("@")[0]] + \
    [f"docker.io/library/{i}" for i in ("haproxy:3.0-alpine", "mariadb:11.4.12", "mariadb:11.8.8")] + \
    [i for f in ("templates/_helpers.tpl", "values.yaml") for i in re.findall(r'docker\.io/library/(?:mariadb|haproxy):[\w.@:-]+', (ROOT / "deploy/charts/database-cluster" / f).read_text()) if ":10.6" not in i]

WORK = pathlib.Path(os.environ.get("DRILL_DIR") or tempfile.gettempdir()) / NAME
ENV = {**os.environ, "KUBECONFIG": str(WORK / "kubeconfig")}
RUN = f"{int(time.time()) % 0xffff:04x}"  # new names each time, so a step can be repeated on one cluster
failures = []


def run(*args, stdin=None, check=True, timeout=600):
    p = subprocess.run([str(a) for a in args], input=stdin, capture_output=True, text=True, env=ENV, timeout=timeout)
    if check and p.returncode:
        raise RuntimeError(f"{' '.join(map(str, args))[:300]}: {p.stderr.strip()[-1500:] or p.stdout.strip()[-1500:]}")
    return p if not check else p.stdout


def kube(*args, **kw):
    return run("kubectl", "-n", NS, *args, **kw)


def get(*args):
    p = kube("get", *args, "-o", "json", check=False)
    return json.loads(p.stdout) if p.returncode == 0 else None


def wait(what, seconds, probe):
    """The first true answer of probe. It is asked for as long as the time allows, an error counts as no."""
    end, last = time.time() + seconds, None
    while time.time() < end:
        try:
            got = probe()
            if got:
                return got
            last = got
        except (RuntimeError, subprocess.TimeoutExpired) as e:
            last = str(e)[-300:]
        time.sleep(3)
    raise RuntimeError(f"{what}: not within {seconds} s ({last})")


def say(ok, text):
    print(("ok    " if ok else "FAIL  ") + text, flush=True)
    if not ok:
        failures.append(text)


def judge(chart, defect, seen, detail):
    want = defect in OPEN[chart]
    say(seen == want, f"{chart:4} {defect}: {'' if seen else 'not seen: '}{DEFECTS[defect]} ({detail})"
        + ("" if seen == want else ". Expected " + ("it: take it out of OPEN" if want else "it to be repaired")))


def refused(out):
    """The operator's webhook held the schedule. Any other error is not D4, and stops the step."""
    if out.returncode and "'spec.schedule.cron' field is immutable" not in out.stderr:
        raise RuntimeError(f"the changed schedule failed for another reason: {out.stderr.strip()[-500:]}")
    return out.returncode != 0


# --- the cluster ---

def cluster():
    """The name `up` made up and wrote down. No other cluster has it, so nothing of anyone else is used or removed."""
    return (WORK / "cluster").read_text()


def pulled(url, name, version, digest):
    path = WORK / f"{name}-{version}.tgz"
    if not path.exists():
        p = run("helm", "pull", *([url] if url.startswith("oci://") else [name, "--repo", url]), "--version", version, "-d", WORK, check=False)
        # The digest of an OCI chart is its manifest's, which helm prints; the other one is the file's.
        if p.returncode or digest not in p.stdout + p.stderr + run("sha256sum", path):
            path.unlink(missing_ok=True)
            raise RuntimeError(f"{path.name} is not the pinned chart: {p.stderr[-500:]}")
    return path


def up():
    if not WORK.exists():
        WORK.mkdir(parents=True)
        (WORK / "cluster").write_text(f"{NAME}-{secrets.token_hex(3)}")
    elif not (WORK / "cluster").exists():
        sys.exit(f"{WORK} is there and is not of this drill: move it, or set DRILL_DIR")
    if cluster() not in run("kind", "get", "clusters").split():
        config = {"kind": "Cluster", "apiVersion": "kind.x-k8s.io/v1alpha4", "networking": {"disableDefaultCNI": True}, "nodes": [{"role": "control-plane"}] + [{"role": "worker"}] * 3}
        run("kind", "create", "cluster", "--name", cluster(), "--image", NODE, "--config", "-", "--kubeconfig", ENV["KUBECONFIG"], stdin=json.dumps(config))
    if not get("namespace", NS):
        run("kubectl", "create", "namespace", NS)
    cilium = [pulled("oci://ghcr.io/mutex-solutions/charts-mirror/cilium", "cilium", CILIUM[1], CILIUM[2]), "-n", "kube-system", "--set",
              "ipam.mode=kubernetes,operator.replicas=1,envoy.enabled=false,hubble.enabled=false,image.useDigest=false,operator.image.useDigest=false"]
    images = IMAGES + sorted(set(re.findall(r'image: "?([^\s"]+)', run("helm", "template", "cilium", *cilium))))
    # kind loads names, not digests. The names are the drill's own, so that no tag of this host moves, and go again.
    names = {f"{cluster()}:{n}": image for n, image in enumerate(images)}
    try:
        for name, image in names.items():
            if run("docker", "image", "inspect", image, check=False).returncode:  # a registry counts pulls
                run("docker", "pull", "-q", image)
            run("docker", "tag", image, name)
        run("kind", "load", "docker-image", "--name", cluster(), *names)
    finally:
        run("docker", "rmi", *names, check=False)
    for name, image in names.items():
        tag, _, digest = image.partition("@")
        for node in ("control-plane", "worker", "worker2", "worker3"):  # the names the kubelet looks for
            for wanted in [tag] + [f"{tag.rpartition(':')[0]}@{digest}"] * bool(digest):
                run("docker", "exec", f"{cluster()}-{node}", "ctr", "-n", "k8s.io", "images", "tag", "--force", f"docker.io/library/{name}", wanted)
    run("helm", "upgrade", "--install", "cilium", *cilium, "--wait", "--timeout", "8m", timeout=560)
    operator = pulled(OPERATOR[1], "mariadb-operator", OPERATOR[2], OPERATOR[3])
    run("helm", "upgrade", "--install", "mariadb-operator", operator, "-n", "mariadb-operator", "--create-namespace", "--set", "crds.enabled=true", "--wait", "--timeout", "8m", timeout=560)
    run("kubectl", "-n", NS, "apply", "-f", "-", stdin=json.dumps({"apiVersion": "v1", "kind": "List", "items": [
        {"apiVersion": "apps/v1", "kind": "Deployment", "metadata": {"name": "store"}, "spec": {
            "selector": {"matchLabels": {"app": "store"}}, "template": {"metadata": {"labels": {"app": "store"}}, "spec": {
                "securityContext": {"runAsUser": 0},
                "containers": [{"name": "rustfs", "image": RUSTFS.partition("@")[0], "ports": [{"containerPort": 9000}], "env": [
                    {"name": "RUSTFS_ACCESS_KEY", "value": KEY}, {"name": "RUSTFS_SECRET_KEY", "value": SECRET},
                    {"name": "RUSTFS_VOLUMES", "value": "/data"}, {"name": "RUSTFS_ADDRESS", "value": ":9000"}],
                    "volumeMounts": [{"name": "data", "mountPath": "/data"}, {"name": "data", "mountPath": "/logs", "subPath": "logs"}]}],
                "volumes": [{"name": "data", "emptyDir": {}}]}}}},
        {"apiVersion": "v1", "kind": "Service", "metadata": {"name": "store"}, "spec": {
            "type": "NodePort", "selector": {"app": "store"}, "ports": [{"port": 9000, "nodePort": 30900}]}}]}))
    kube("rollout", "status", "deployment/store", "--timeout=300s")
    wait("the bucket", 60, lambda: s3("PUT", f"/{BUCKET}") or "<Name>" in s3("GET", f"/{BUCKET}?list-type=2"))


def down():
    if not (WORK / "cluster").exists():
        return print(f"nothing of this drill in {WORK}")
    run("kind", "delete", "cluster", "--name", cluster())
    shutil.rmtree(WORK)


def s3(method, path):
    node = run("docker", "inspect", "-f", "{{.NetworkSettings.Networks.kind.IPAddress}}", f"{cluster()}-worker").strip()
    return run("curl", "-sS", "--max-time", 20, "-X", method, "--aws-sigv4", "aws:amz:us-east-1:s3", "--user", f"{KEY}:{SECRET}", f"http://{node}:30900{path}")


def when(file):
    """The second a backup started, as the portal gives it to the operator."""
    return "{}{}{}{}-{}{}-{}{}T{}{}:{}{}:{}{}Z".format(*re.search(r"\d{14}", file)[0])


def files(db):
    """The names of a database's backups in the store, oldest first."""
    raw = s3("GET", f"/{BUCKET}?list-type=2&prefix=proxcloud%2F{db}%2F")
    return sorted(k.rsplit("/", 1)[1] for k in re.findall(r"<Key>([^<]+)</Key>", raw))


# --- one database ---

def chart(which):
    return ROOT / "deploy/charts/database-cluster" if which == "tree" else pulled("oci://ghcr.io/mutex-solutions/charts/database-cluster", "database-cluster", *PUBLISHED[which])


def secret(name, **data):
    kube("apply", "-f", "-", stdin=json.dumps({"apiVersion": "v1", "kind": "Secret", "metadata": {"name": name}, "stringData": data}))


class DB:
    def __init__(self, which, db, version="11.8", instances=1, restore=None, at="", root_of=None, size=2, backups=True, pitr=False):
        self.id, self.chart = db, which
        s3_block = {"endpoint": "http://store:9000", "bucket": BUCKET, "pathStyle": True, "credsSecret": f"{db}-backup-s3"}
        self.values = {
            "engine": "mariadb", "engineVersion": version, "instances": instances, "resources": {"cpu": "500m", "memoryGi": 1},
            "storage": {"sizeGi": size}, "network": {"allowedCidrs": []}, "scheduling": {"zoneKey": "kubernetes.io/hostname"},
            "proxcloud": {"projectId": "0" * 24, "resourceId": db, "displayName": db},
            "databases": [{"name": "shop"}], "users": [{"name": "own", "databases": ["shop"]}],
            "backup": {"enabled": True, "schedule": "0 2 * * 0", "retentionDays": 7, "s3": s3_block},
            "mariadb": {"haproxy": {"memoryGi": 1, "cpu": "50m"}},
        }
        self.values["backup"]["enabled"] = backups
        if restore:
            self.values["restore"] = {"sourceId": restore, "credsSecret": f"{db}-backup-s3", "s3": s3_block, **({"targetTime": at} if at else {}), **({"pitr": True} if pitr else {})}
        if root_of:  # what the portal has to do for a restore: the copy carries the root password of its source
            secret(f"{db}-root", password=base64.b64decode(get("secret", f"{root_of}-root")["data"]["password"]).decode())
        secret(f"{db}-auth", password="first-password")
        secret(f"{db}-u-own", username="own", password="own-password")
        secret(f"{db}-backup-s3", AWS_ACCESS_KEY_ID=KEY, AWS_SECRET_ACCESS_KEY=SECRET)
        self.apply()

    def apply(self, check=True):
        # The operator's User for app is there before the chart's. ArgoCD applies over it, as kubectl does; helm has to be told
        # to take it, and then leaves its fields as they are.
        out = run("helm", "upgrade", "--install", self.id, chart(self.chart), "-n", NS, "--take-ownership", "-f", "-", stdin=json.dumps(self.values), check=False)
        if out.returncode == 0:
            out = kube("apply", "-f", "-", stdin=run("helm", "get", "manifest", self.id, "-n", NS), check=False)
        if check and out.returncode:
            raise RuntimeError(f"{self.id} on chart {self.chart}: {out.stderr.strip()[-1500:]}")
        return out

    def sync(self, seconds=600):
        """apply as ArgoCD does it: a wave only once the one before is healthy. In wave 0 that is the MariaDB."""
        waves = {}
        for doc in re.split(r"^---$", run("helm", "template", self.id, chart(self.chart), "-n", NS, "-f", "-", stdin=json.dumps(self.values)), flags=re.M):
            if re.search(r"^kind:", doc, re.M):
                wave = re.search(r'^    argocd\.argoproj\.io/sync-wave: "(\d+)"', doc, re.M)
                waves.setdefault(int(wave[1]) if wave else 0, []).append(doc)
        for wave in sorted(waves):
            kube("apply", "-f", "-", stdin="\n---\n".join(waves[wave]))
            if wave == 0:
                self.healthy(seconds)
        self.apply()  # and what the chart has no more goes

    def mariadb(self):
        return get("mariadb", self.id) or {}

    def healthy(self, seconds):
        def probe():
            db = self.mariadb()
            sts = get("statefulset", self.id) or {}
            return any(c["type"] == "Ready" and c["status"] == "True" for c in db.get("status", {}).get("conditions", [])) and \
                sts.get("status", {}).get("readyReplicas") == self.values["instances"] and \
                sts["status"].get("updatedReplicas") == self.values["instances"]
        wait(f"{self.id} ready", seconds, probe)

    def ready(self, seconds=420):
        self.healthy(seconds)
        # The first start on a restored directory runs a server without a port for mariadb-upgrade. The operator calls that ready.
        wait(f"{self.id} on its port", 120, lambda: {self.sql("SELECT @@port", i) for i in range(self.values["instances"])} == {"3306"})
        kube("rollout", "status", f"deployment/{self.id}-haproxy", "--timeout=180s")
        return self

    def uids(self):
        pods = [get("pod", f"{self.id}-{i}") for i in range(self.values["instances"])]
        if None in pods:
            raise RuntimeError(f"{self.id}: an instance has no pod")
        return [p["metadata"]["uid"] for p in pods]

    def restarted(self, before, seconds=600):
        """Every instance is another pod than before, and ready. Right after an apply that restarts it a database still
        counts as ready, until the operator has seen the change."""
        wait(f"{self.id}: every instance restarted", seconds, lambda: not set(before) & set(self.uids()))
        return self.ready(seconds)

    def sql(self, statement, pod=0, user="root", password=None):
        login = f"-uroot -p\"$MARIADB_ROOT_PASSWORD\"" if user == "root" else f"-h 127.0.0.1 -u{user} -p{password}"
        return kube("exec", f"{self.id}-{pod}", "-c", "mariadb", "--", "sh", "-c", f'mariadb {login} -N -B -e "$0"', statement, timeout=90).strip()

    def fill(self, rows, pod=0):
        wait("the database app", 120, lambda: self.sql("SHOW DATABASES LIKE 'app'", pod))  # made after the server is ready
        self.sql(f"USE app; CREATE TABLE IF NOT EXISTS t (n INT PRIMARY KEY AUTO_INCREMENT, v CHAR(36)); INSERT INTO t (v) SELECT UUID() FROM seq_1_to_{rows}", pod)

    def rows(self, pod=0):
        try:
            return int(self.sql("SELECT COUNT(*) FROM app.t", pod))
        except RuntimeError as e:
            if "ERROR 1146" in str(e) or "ERROR 1049" in str(e):  # no such table, no such database
                return "no table"
            raise  # an instance that does not answer says nothing about its rows

    def lose_a_replica(self, rows):
        """The third instance is away while the first writes rows, and longer than the first keeps its logs."""
        self.sql("STOP ALL SLAVES", 2)
        self.fill(rows)

        def purged():
            self.sql("FLUSH BINARY LOGS; PURGE BINARY LOGS BEFORE NOW() + INTERVAL 1 DAY")
            return len(self.sql("SHOW BINARY LOGS").splitlines()) == 1
        wait("the logs of the primary are gone", 180, purged)
        self.sql("START ALL SLAVES", 2)

    def cannot_follow(self):
        return re.search(r"\b1236\b", self.sql("SHOW ALL SLAVES STATUS", 2))

    def backups(self):
        """The objects that take backups: not the template for a replica's copy."""
        return [b for b in get("physicalbackups")["items"] if b["spec"]["mariaDbRef"]["name"] == self.id and not b["spec"]["schedule"].get("suspend")]

    def limits(self):
        return dict(line.split("\t") for line in self.sql("SELECT user, max_user_connections FROM mysql.user WHERE user IN ('app','own')").splitlines())

    def backed_up(self, more_than=0, seconds=240):
        return wait(f"{self.id}: more than {more_than} backups", seconds, lambda: len(files(self.id)) > more_than and files(self.id))

    def back_up_now(self):
        had = self.backed_up()  # the first one, which starts by itself
        self.values["backup"]["runAt"] = time.strftime("%Y%m%d-%H%M%S", time.gmtime())
        self.apply()
        return self.backed_up(len(had))


# --- the defects ---

def single(which):
    p = f"pc-d-{RUN}{which[0] == 't':d}"
    db = DB(which, p + "001", version="11.4").ready()
    db.backed_up()
    db.fill(100)
    first = db.back_up_now()
    older = when(first[-1])
    db.fill(50)
    first = db.back_up_now()

    judge(which, "D5", db.limits() != {"app": "0", "own": "0"}, f"max_user_connections {db.limits()}")
    if which == "tree":
        pool = db.sql("SELECT @@innodb_buffer_pool_size")
        say(pool == str(512 << 20), f"tree the buffer pool is half of the memory of 1 GiB ({pool})")

    kube("patch", "secret", f"{db.id}-auth", "--type=merge", "-p", '{"stringData":{"password":"second-password"}}')
    try:
        wait("the new password", 90, lambda: db.sql("SELECT 1", user="app", password="second-password") == "1")
        judge(which, "D6", False, "the new password works")
    except RuntimeError:
        judge(which, "D6", db.sql("SELECT 1", user="app", password="first-password") == "1", "the old one still does")

    # What the portal reads as the last run: the second of status.lastScheduleTime is the one in the file's name.
    last = db.backups()[0]["status"]["lastScheduleTime"]
    say(f"physicalbackup-{re.sub('[^0-9]', '', last)}.xb.gz" == files(db.id)[-1], f"{which:4} the file carries the second of the last run ({last}, {files(db.id)[-1]})")

    pod = get("pod", f"{db.id}-0")["metadata"]["uid"]
    db.values["backup"]["schedule"] = "0 3 * * *"
    out = db.apply(check=False)
    judge(which, "D4", refused(out), "by the operator's webhook" if out.returncode else "applied")
    if out.returncode == 0:
        after = db.backed_up(len(first))
        crons = [b["spec"]["schedule"]["cron"] for b in db.backups()]
        say(set(first) <= set(after) and crons == ["0 3 * * *"], f"{which:4} the new schedule took a backup, the files of the old one stay, one object is left ({after}, {crons})")
        db.values["backup"]["retentionDays"] = 5
        now = db.back_up_now()
        say(len(db.backups()) == 1, f"{which:4} retention and a run by hand change the object in place ({now})")
        say(get("pod", f"{db.id}-0")["metadata"]["uid"] == pod, f"{which:4} the database did not restart for it")
    else:
        db.values["backup"]["schedule"] = "0 2 * * 0"
        db.apply()

    copy = DB(which, p + "002", version="11.4", restore=db.id)
    try:
        copy.ready(300)
        judge(which, "D1", False, "it is ready")
    except RuntimeError as e:
        judge(which, "D1", True, str(e)[-60:])
    good = DB(which, p + "003", version="11.4", restore=db.id, at=older, root_of=db.id).ready()
    say(good.rows() == 100 and db.rows() == 150, f"{which:4} with the root password of the source it does, from the backup of {older} and not the newest: {good.rows()} of {db.rows()} rows")
    wide = DB(which, p + "006", version="11.4", instances=3, restore=db.id, at=older, root_of=db.id)
    try:
        wide.ready()
        judge(which, "D11", False, "three instances are ready")
    except RuntimeError:
        info = kube("exec", f"{wide.id}-1", "-c", "mariadb", "--", "grep", "binlog_pos", "/var/lib/mysql/mariadb_backup_info").strip()
        judge(which, "D11", info == "binlog_pos =", f"{wide.rows(1)} rows on the second instance, not ready, '{info}'")

    db.values["engineVersion"] = "11.8"
    db.apply()
    wait("11.8", 300, lambda: db.sql("SELECT VERSION()").startswith("11.8"))
    db.ready()
    old = kube("exec", f"{db.id}-0", "-c", "mariadb", "--", "sh", "-c", 'mariadb-upgrade -uroot -p"$MARIADB_ROOT_PASSWORD" --check-if-upgrade-is-needed', check=False)
    judge(which, "D10", old.returncode == 0, (old.stdout + old.stderr).strip()[-120:])

    db.values["instances"] = 3
    db.apply()
    wait("three instances that answer", 300, lambda: [db.sql("SELECT 1", i) for i in range(3)] == ["1"] * 3)
    time.sleep(60)
    counts = [db.rows(i) for i in range(3)]
    judge(which, "D2", counts != [150] * 3, f"rows on each instance: {counts}")


def three(which):
    db = DB(which, f"pc-d-{RUN}{which[0] == 't':d}004", instances=3).ready(600)
    db.fill(100)
    logs = db.sql("SELECT @@binlog_expire_logs_seconds, @@max_binlog_total_size")
    judge(which, "D8", logs != f"259200\t{(2 * 1024 // 5) << 20}", f"binlog_expire_logs_seconds, max_binlog_total_size: {logs}")

    before = db.back_up_now()
    job = next(j for j in get("jobs")["items"] if j["metadata"]["name"].startswith(db.id))
    spec = job["spec"]["template"]["spec"]
    limits = [v["emptyDir"].get("sizeLimit") for v in spec["volumes"] if "emptyDir" in v]
    asks = [(c.get("resources") or {}).get(k, {}).get("ephemeral-storage") for c in spec["containers"] + spec["initContainers"] for k in ("requests", "limits")]
    timeout = db.backups()[0]["spec"]["timeout"]
    judge(which, "D9", (limits, set(asks), timeout[:3]) not in ((["9216Mi"], {"20Gi"}, "12h"), (["9Gi"], {"20Gi"}, "12h")), f"emptyDir limits {limits}, the job's {asks}, timeout {timeout}")

    kube("patch", "mariadb", db.id, "--type=merge", "-p", '{"spec":{"replication":{"primary":{"podIndex":1}}}}')
    wait("the switchover", 180, lambda: db.mariadb()["status"].get("currentPrimaryPodIndex") == 1)
    db.ready()
    db.fill(50, pod=1)
    after = db.back_up_now()
    say(True, f"{which:4} a backup before and one after the primary moved ({after})")
    copy = DB(which, db.id[:-1] + "7", instances=3, restore=db.id, at=when(before[-1]), root_of=db.id).ready(600)
    rows = [copy.rows(i) for i in range(3)]
    say(rows == [100] * 3, f"{which:4} the backup of {when(before[-1])}, not the newest, is on all three instances of a new database: rows {rows}, the source has {db.rows(1)}")

    # A replica that was away for longer than the primary keeps its logs. The log the copy was made with is not enough.
    uid, errors = get("pod", f"{copy.id}-2")["metadata"]["uid"], set()

    def back(rows):
        errors.update([1236] if copy.cannot_follow() else [])
        return copy.rows(2) == rows
    copy.lose_a_replica(20)
    try:
        wait("the replica", 420 if which == "tree" else 150, lambda: back(120))
        copy.ready(300).fill(5)
        wait("the replica follows again", 60, lambda: back(125))
        judge(which, "D12", get("pod", f"{copy.id}-2")["metadata"]["uid"] == uid, f"made again, and follows; errors {errors}")
    except RuntimeError as e:
        judge(which, "D12", True, f"errors {errors}; {e}")
    if which == "tree":
        # A replica is lost while a sync names another template: the operator needs it before the database is ready.
        copy.values["mariadb"]["stagingGi"] = 19
        copy.lose_a_replica(5)
        copy.sync()
        wait("the replica follows once more", 420, lambda: copy.rows(2) == 130)
        say(True, "tree a replica that is lost while a sync renames the template is made again")
    say(copy.rows() in (120, 125, 130) and copy.mariadb()["status"]["currentPrimaryPodIndex"] == 0, f"{which:4} the primary kept its rows ({copy.rows()}) and its place")

    db.sql("STOP ALL SLAVES SQL_THREAD", 0)  # a replica that is behind, as under load
    db.fill(50, pod=1)
    db.values["instances"] = 1
    db.apply()
    wait("one instance", 300, lambda: get("pod", f"{db.id}-1") is None)
    try:
        db.ready(240)
        judge(which, "D3", db.rows() != 200, f"{db.rows()} of 200 rows, the ones the kept instance had applied")
    except RuntimeError:  # the primary was the second instance, which is gone, and the operator names no other one
        judge(which, "D3", True, f"{db.rows()} of 200 rows, and {[c['message'] for c in db.mariadb()['status']['conditions'] if c['type'] == 'Ready']}")


def delete(which):
    db = DB(which, f"pc-d-{RUN}{which[0] == 't':d}005").ready()
    run("helm", "uninstall", db.id, "-n", NS)
    wait("the pods are gone", 180, lambda: get("pod", f"{db.id}-0") is None)
    time.sleep(20)
    left = [c["metadata"]["name"] for c in get("pvc")["items"] if c["metadata"]["name"].startswith(f"storage-{db.id}-")]
    judge(which, "D7", bool(left), f"{left}")


def outage(which):
    """A replica that is away while the primary writes more than the logs may take. Without backups nothing could make it
    again, so the logs have to stay. With backups turned on later it is made again."""
    db = DB(which, f"pc-d-{RUN}{which[0] == 't':d}008", instances=3, backups=False).ready(600)
    db.fill(10)
    db.sql("CREATE TABLE app.b (n INT PRIMARY KEY AUTO_INCREMENT, v LONGBLOB)")

    def away():
        """600 MiB of logs, more than a fifth of the 2 GiB, on the instance that takes the writes now. The data does not stay."""
        primary = db.mariadb()["status"]["currentPrimaryPodIndex"]
        replica = 1 if primary == 2 else 2
        db.sql("STOP ALL SLAVES", replica)
        for _ in range(6):
            db.sql("USE app; INSERT INTO b (v) SELECT REPEAT('x', 1048576) FROM seq_1_to_100; TRUNCATE b", primary)
        db.fill(10, primary)
        db.sql("START ALL SLAVES", replica)
        return replica, sum(int(line.split("\t")[1]) for line in db.sql("SHOW BINARY LOGS", primary).splitlines()) >> 20
    pods = db.uids()
    replica, kept = away()
    wait("the replica", 180, lambda: db.rows(replica) == 20)
    say(kept >= 600 and db.uids() == pods, f"{which:4} without backups the logs stay ({kept} MiB), and a replica that was away follows again by itself")
    if which == "old":
        return
    db.values["backup"]["enabled"] = True
    db.sync()
    pods = db.restarted(pods).uids()
    say(True, f"{which:4} backups turned on later: every instance restarted, and is ready")
    db.backed_up()
    replica, kept = away()
    wait("the replica is made again", 420, lambda: db.rows(replica) == 30)
    db.ready()
    say(kept < 600 and db.uids()[replica] != pods[replica], f"{which:4} from then on the logs go ({kept} MiB are left), and the replica is made again")


def repair():
    """A replica with another error than a missing log: its repair begins after five minutes. This is what the portal goes by
    when it refuses a restart before that, and takes one after it (dbaas.holdForRepair)."""
    db = DB("tree", f"pc-d-{RUN}1009", instances=3).ready(600)
    db.fill(10)
    db.backed_up()
    db.sql("SET sql_log_bin = 0; INSERT INTO app.t VALUES (1000, 'only here')", 2)
    db.sql("INSERT INTO app.t VALUES (1000, 'from the primary')")
    failed = time.time()

    def seen():
        """What the portal reads: is the repair on, has it begun, and the numbers of the error."""
        mariadb = db.mariadb()
        begun = any(c["type"] == "ReplicaRecovered" and c["status"] == "False" for c in mariadb["status"]["conditions"])
        replica = mariadb["status"]["replication"]["replicas"][f"{db.id}-2"]
        return mariadb["spec"]["replication"]["replica"]["recovery"]["enabled"], begun, replica["lastIOErrno"], replica["lastSQLErrno"]
    wait("the error is in the status", 60, lambda: seen()[3])
    say(seen() == (True, False, 0, 1062), f"tree the error of a replica is in the status after {time.time() - failed:.0f} s, and its repair has not begun: {seen()}")
    wait("the repair begins", 480, lambda: seen()[1])
    begun, pods = time.time() - failed, db.uids()
    db.values["restartedAt"] = "2026-01-01T00:00:00Z"
    db.values["mariadb"]["parameters"] = {"max_connections": "77"}
    db.apply()
    db.restarted(pods, 900)
    got = [db.sql("SELECT (SELECT COUNT(*) FROM app.t WHERE v <> 'only here'), @@max_connections", i) for i in range(3)]
    say(got == ["11\t77"] * 3, f"tree a restart and a parameter after the repair began ({begun:.0f} s) reach every instance once it is over: rows and max_connections {got}")


def update(came):
    """Databases made on a published chart take the chart of this tree, wave by wave: one with a changed schedule, which
    0.6.2 refuses, a restored one, 10.11 with three instances whose replica was made again before, and one that asked for a
    replay."""
    p = f"pc-d-{RUN}2{came[0] == 'l':d}1"
    db = DB(came, p + "1").ready()
    db.fill(100)
    db.back_up_now()
    copy = DB(came, p + "2", restore=db.id, root_of=db.id).ready()
    triple = DB(came, p + "3", version="10.11", instances=3).ready(600)
    triple.fill(100)
    triple.backed_up()
    had = db.backed_up()
    db.values["backup"]["schedule"] = "0 4 * * *"
    say(refused(db.apply(check=False)) == (came == "old"), f"{came:4} the schedule change before the update is {'refused' if came == 'old' else 'applied'}")
    if came != "old":
        db.backed_up(len(had))  # the new object takes one at once
    copy.backed_up()
    # What portals up to v0.16 wrote for a restore to a time. The operator adds the store of the source to it, which its
    # webhook then holds.
    replay = DB(came, p + "4", version="10.11", restore=triple.id, at=when(triple.backed_up()[-1]), pitr=True)
    wait("the operator's own part of the restore", 60, lambda: "s3" in replay.mariadb()["spec"]["bootstrapFrom"])
    asked = replay.mariadb()["spec"]["bootstrapFrom"]
    replay.chart = "tree"
    out = replay.apply(check=False)
    say("pointInTimeRecoveryRef" in asked and out.returncode == 0 and "restoreJob" in replay.mariadb()["spec"]["bootstrapFrom"],
        f"tree {replay.id} from {PUBLISHED[came][0]}, a restore that asked for a replay, takes the chart {out.stderr.strip()[-300:] if out.returncode else ''}".strip())
    # The portal does not move a database with an instance away (dbaas.mariaDBNotWhole): now and then the restart for the new
    # chart then waits for the repair, and the repair for the restart. So the replica first, by hand, as the guide has it.
    triple.lose_a_replica(20)
    wait("the replica cannot follow", 120, triple.cannot_follow)
    pods = triple.uids()
    kube("patch", "mariadb", triple.id, "--type=merge", "-p", json.dumps({"spec": {"replication": {"replica": {
        "bootstrapFrom": {"physicalBackupTemplateRef": {"name": triple.backups()[0]["metadata"]["name"]}}, "recovery": {"enabled": True}}}}}))
    wait("the replica has the rows", 420, lambda: triple.rows(2) == 120)
    triple.ready(300)
    say([a == b for a, b in zip(pods, triple.uids())] == [True, True, False], f"{came:4} the replica of {triple.id} is made again by the patch of the guide, and nothing else restarted")
    for d in (db, copy, triple):
        had, pods = files(d.id), d.uids()
        d.chart = "tree"
        took = time.time()
        what = f"tree {d.id} from {PUBLISHED[came][0]} ({d.values['engineVersion']}, {d.values['instances']}{', repaired before' if d is triple else ''})"
        try:
            d.sync(900)
            say(True, f"{what} takes the chart")
        except RuntimeError as e:
            say(False, f"{what} does not take the chart: {e}")
            continue
        d.restarted(pods)
        took = time.time() - took
        objects = [b["metadata"]["name"] for b in d.backups()]
        crons = [b["spec"]["schedule"]["cron"] for b in d.backups()]
        want = len(had) + 1  # one backup from the new object
        after = d.backed_up(len(had))
        jobs = [j["metadata"]["name"] for j in get("jobs")["items"] if j["metadata"]["name"].startswith(objects[0])]
        rows = [d.rows(i) for i in range(d.values["instances"])]
        say(set(had) <= set(after) and len(after) == want and len(jobs) == 1 and crons == [d.values["backup"]["schedule"]] and set(rows) == {120 if d is triple else 100},
            f"{what}: restarted and ready after {took:.0f} s, rows {rows}, backups {len(had)} then {len(after)}, of {objects} with {crons}: {jobs}")
        try:
            wait("no limit of its own", 120, lambda: d.limits() == {"app": "0", "own": "0"})  # noqa: B023
        except RuntimeError:
            pass
        user = get("users.k8s.mariadb.com", f"{d.id}-user")["spec"]
        say((d.limits(), user.get("maxUserConnections")) == ({"app": "0", "own": "0"}, 0), f"{what}: connections of the users {d.limits()}, of the operator's object {user.get('maxUserConnections')}")
        logs = d.sql("SELECT @@binlog_expire_logs_seconds")
        say(d is not triple or logs == "259200", f"{what}: runs {d.sql('SELECT VERSION()')}, binary logs expire after {logs} s")


def big():
    # The chart's own limits, for a machine with a disk of 40 GiB: 20 GiB for a restore, 45 % of them for a backup. Over
    # them the kubelet stops the job, and this waits for an hour and fails.
    fits = lambda top, limit: (top <= limit, f"{top} MiB of the {limit} that a disk of 40 GiB has for it")  # noqa: E731
    gib = int(os.environ.get("DRILL_GIB", "4"))
    db = DB("tree", f"pc-d-{RUN}3011", size=gib * 3)
    db.values["resources"] = {"cpu": "4", "memoryGi": 4}
    db.apply()
    db.ready()
    had = db.backed_up()
    db.sql("CREATE TABLE app.b (n INT PRIMARY KEY AUTO_INCREMENT, v LONGBLOB)")
    for _ in range(gib * 2):  # 512 MiB of random bytes each, 128 KiB a row
        kube("exec", f"{db.id}-0", "-c", "mariadb", "--", "bash", "-c", "(echo 'SET autocommit=0;'; head -c 536870912 /dev/urandom | base64 -w 174764 | sed 's/.*/INSERT INTO b (v) VALUES (FROM_BASE64(\"&\"));/'; echo 'COMMIT;') | mariadb -uroot -p\"$MARIADB_ROOT_PASSWORD\" --max-allowed-packet=64M app", timeout=900)
    sums = db.sql("CHECKSUM TABLE app.b")

    def peak(prefix, done):
        top, took = 0, time.time()
        while not done():
            if time.time() - took > 3600:
                raise RuntimeError(f"{prefix}: not over after an hour, {top} MiB staged so far")
            for pod in get("pods")["items"]:
                if pod["metadata"]["name"].startswith(prefix) and pod["spec"].get("nodeName"):
                    path = f"/var/lib/kubelet/pods/{pod['metadata']['uid']}/volumes/kubernetes.io~empty-dir"
                    out = run("docker", "exec", pod["spec"]["nodeName"], "du", "-sm", path, check=False).stdout.split()
                    top = max(top, int(out[0]) if out else 0)
            time.sleep(1)
        return top, time.time() - took

    db.values["backup"]["runAt"] = "20260101-000000"
    db.apply()
    top, took = peak(db.id + "-b", lambda: len(files(db.id)) > len(had))
    ok, room = fits(top, 9216)
    say(ok, f"tree the backup of {gib} GiB staged {room}, and took {took:.0f} s")
    copy = DB("tree", f"pc-d-{RUN}3012", restore=db.id, root_of=db.id, size=gib * 3)

    def up_again():
        try:
            return copy.sql("CHECKSUM TABLE app.b") == sums
        except RuntimeError:
            return False
    top, took = peak(copy.id, up_again)
    ok, room = fits(top, 20480)
    say(ok, f"tree its restore staged {room}, was up after {took:.0f} s, and the checksums are equal")


def main(steps):
    if steps == ["all"]:
        if WORK.exists():
            sys.exit(f"{WORK} is there, perhaps from an earlier `up`: run the steps by name, or `down` first")
        try:
            play(steps)
        finally:
            down()
    else:
        play(steps)
    if failures:
        sys.exit(f"{len(failures)} failed")


def play(steps):
    if "up" in steps or steps == ["all"]:
        up()
    jobs = [(f, w) for f in (single, three, delete, outage) for w in ("old", "tree") if f.__name__ in steps or steps == ["all"]]
    jobs += [(update, came) for came in PUBLISHED if "update" in steps or steps == ["all"]]
    jobs += [(repair,)] if "repair" in steps or steps == ["all"] else []
    jobs += [(big,)] if "big" in steps else []
    with concurrent.futures.ThreadPoolExecutor(max_workers=8) as pool:
        for job, done in [(j, pool.submit(*j)) for j in jobs]:
            try:
                done.result()
            except Exception as e:  # noqa: BLE001  one part that stops must not hide what the others found
                say(False, f"{job[0].__name__} {' '.join(job[1:])} stopped: {e}")
    if "down" in steps:
        down()


if __name__ == "__main__":
    main(sys.argv[1:] or ["all"])
