#!/usr/bin/env python3
"""Measure the disk bytes and the times of runner VMs. Only reads counters; docs/github-runners.md says how to use it.

  mark    append one observation to a JSON-lines file
  report  pair the observations and print median and p95 per phase, workload and store
"""
import argparse
import datetime
import json
import math
import pathlib
import statistics
import sys
import time

PHASES = ("baseline", "clone", "job", "idle-pool")
EVENTS = ("assigned", "seen", "clone-accepted", "clone-done", "agent-up", "online", "first-step", "job-done", "vm-gone")
SECTOR = 512  # the unit of /sys/block/*/stat, whatever the drive's own sector size
HOST = {"read": 2, "written": 6, "discarded": 13}  # field numbers in stat; an old kernel has no discard fields
DAY = 86400


def leaves(sys_root, names):
    """The whole disks under the named devices, each once: a mapped device or a partition only repeats its disk's bytes."""
    todo, found = [], set()
    for name in names:
        path = sys_root / "class/block" / name
        todo.append(path if path.exists() else sys_root / "block" / name)
    while todo:
        path = todo.pop().resolve(strict=True)
        if (path / "partition").exists():
            path = path.parent
        below = list((path / "slaves").iterdir()) if (path / "slaves").is_dir() else []
        if below:
            todo += below
        else:
            found.add(path)
    return found


def host_counters(sys_root, names):
    out = {}
    for path in leaves(sys_root, names):
        stat = (path / "stat").read_text().split()
        out[path.name] = {k: int(stat[i]) * SECTOR if i < len(stat) else None for k, i in HOST.items()}
    return out


def vm_counters(text):
    """The counters of `pvesh get /nodes/<node>/qemu/<vmid>/status/current --output-format json`."""
    row = json.loads(text)
    return {"vmid": row.get("vmid"), "uptime": row.get("uptime"), "read": row.get("diskread"), "written": row.get("diskwrite")}


def delta(before, after):
    """None is unknown: a counter that is missing or went back is never a zero or a negative number."""
    if before is None or after is None or after < before:
        return None
    return after - before


def add(values):
    values = list(values)
    return None if not values or None in values else sum(values)


def host_delta(start, end):
    a, b = start.get("host"), end.get("host")
    if not a or not b or a.keys() != b.keys() or not start.get("boot") or start["boot"] != end.get("boot"):
        return dict.fromkeys(HOST)
    return {k: add(delta(a[d][k], b[d][k]) for d in a) for k in HOST}


def guest_delta(rows, vms):
    """Bytes the guests asked for between the first and the last sample of each VM."""
    samples = {}
    for row in rows:
        if row.get("vm"):
            samples.setdefault(row["vm"]["vmid"], []).append(row["vm"])
    unknown = {"read": None, "written": None}
    if None in samples or len(samples) != vms:
        return unknown
    for seq in samples.values():
        if len(seq) < 2 or any(delta(a["uptime"], b["uptime"]) is None for a, b in zip(seq, seq[1:])):
            return unknown  # one sample, or the guest restarted
    return {k: add(delta(a[k], b[k]) for seq in samples.values() for a, b in zip(seq, seq[1:])) for k in unknown}


def summary(values):
    known = sorted(v for v in values if v is not None)
    out = {"known": len(known), "unknown": len(values) - len(known)}
    if known:
        out["median"] = statistics.median(known)
        out["p95"] = known[math.ceil(0.95 * len(known)) - 1]  # nearest rank
    return out


def load(lines):
    runs = {}
    for line in lines:
        if not line.strip():
            continue
        row = json.loads(line)
        points = runs.setdefault((row["run"], row["phase"]), {})
        key = point = row["point"]
        if point in EVENTS and point in points and row.get("vm") and points[point].get("vm"):
            if row["vm"]["vmid"] != points[point]["vm"]["vmid"]:
                key = (point, row["vm"]["vmid"])  # another VM of a run with several jobs; the first row keeps the event's time
        if key in points:
            raise ValueError(f"run {row['run']}, phase {row['phase']}: {point} is recorded twice")
        points[key] = row
    return runs


def report(lines):
    runs, groups = load(lines), {}
    for (run, phase), points in runs.items():
        start, end = points.get("start"), points.get("end")
        any_row = start or end or next(iter(points.values()))
        group = groups.setdefault((phase, any_row["workload"], any_row["store"]), {"finished": 0, "failed": 0, "incomplete": 0, "values": {}})
        if any(row.get("failed") for row in points.values()):
            group["failed"] += 1
            continue
        if not start or not end:
            group["incomplete"] += 1
            continue
        group["finished"] += 1
        window = end["sampled"] - start["sampled"]
        share = 1 / start["count"]
        if phase == "idle-pool":
            share = share * DAY / window if window > 0 else None  # per pool and day
        host = host_delta(start, end)
        base = runs.get((run, "baseline"), {})
        rate = dict.fromkeys(HOST)
        if {"start", "end"} <= base.keys() and not base["end"].get("failed") and base["start"].get("host", {}).keys() == start.get("host", {}).keys():
            seconds = base["end"]["sampled"] - base["start"]["sampled"]
            if seconds > 0:
                rate = {k: v if v is None else v / seconds for k, v in host_delta(base["start"], base["end"]).items()}
        values = {}
        for key, total in host.items():
            values[f"host.{key}"] = None if total is None or share is None else total * share
            if phase != "baseline":
                known = total is not None and rate[key] is not None and share is not None
                values[f"host.{key}.minus-baseline"] = (total - rate[key] * window) * share if known else None
        if phase in ("job", "idle-pool"):
            rows = sorted(points.values(), key=lambda row: row["sampled"])
            for key, total in guest_delta(rows, start["count"]).items():
                values[f"guest.{key}"] = None if total is None or share is None else total * share
        values["seconds"] = delta(start["sampled"], end["at"])
        for event in EVENTS:
            if event in points:
                values[f"seconds.{event}"] = delta(start["sampled"], points[event]["at"])
        for key, value in values.items():
            group["values"].setdefault(key, []).append(value)
    return [{"phase": phase, "workload": workload, "store": store, "bytesPer": {"idle-pool": "pool-day", "baseline": "run"}.get(phase, "job"),
             **{k: g[k] for k in ("finished", "failed", "incomplete")},
             "metrics": {k: summary(v) for k, v in g["values"].items()}} for (phase, workload, store), g in sorted(groups.items())]


def when(text):
    at = datetime.datetime.fromisoformat(text)
    if at.tzinfo is None:
        raise argparse.ArgumentTypeError("give the time with its zone, for example 2027-01-05T10:00:00Z")
    return at.timestamp()


def count(text):
    if (n := int(text)) < 1:
        raise argparse.ArgumentTypeError("must be at least 1")
    return n


def mark(args):
    row = {"run": args.run, "phase": args.phase, "point": args.point, "workload": args.workload, "store": args.store,
           "count": args.count, "failed": args.failed, "at": args.at if args.at is not None else time.time()}
    if args.vm_status:
        row["vm"] = vm_counters(sys.stdin.read() if args.vm_status == "-" else pathlib.Path(args.vm_status).read_text())
    if args.point in ("start", "end"):
        if not args.dev:
            raise SystemExit("start and end need --dev")
        time.sleep(args.settle)  # caches write back after the last step
        row["host"] = host_counters(args.sys, args.dev)
        row["boot"] = args.boot_id.read_text().strip()
    row["sampled"] = time.time()
    with open(args.file, "a", encoding="utf-8") as out:
        out.write(json.dumps(row) + "\n")


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    commands = parser.add_subparsers(dest="command", required=True)
    m = commands.add_parser("mark")
    m.add_argument("file")
    m.add_argument("--run", required=True, help="one name per repetition; its baseline, clone and job phases share it")
    m.add_argument("--phase", required=True, choices=PHASES)
    m.add_argument("--point", required=True, choices=("start", "end") + EVENTS)
    m.add_argument("--workload", required=True)
    m.add_argument("--store", required=True)
    m.add_argument("--dev", action="append", help="a device of the store, for example nvme0n1 or dm-3; repeat it for each vdev of a ZFS pool")
    m.add_argument("--count", type=count, default=1, help="jobs at once, or idle pools, that this run covers")
    m.add_argument("--vm-status", metavar="FILE", help="JSON of the VM's status/current, - for standard input")
    m.add_argument("--settle", type=float, default=60, help="seconds to wait before the counters of start and end are read")
    m.add_argument("--at", type=when, help="time of the step, when it is not now")
    m.add_argument("--failed", action="store_true")
    m.add_argument("--sys", type=pathlib.Path, default="/sys", help=argparse.SUPPRESS)
    m.add_argument("--boot-id", type=pathlib.Path, default="/proc/sys/kernel/random/boot_id", help=argparse.SUPPRESS)
    r = commands.add_parser("report")
    r.add_argument("file", nargs="+")
    args = parser.parse_args(argv)
    if args.command == "mark":
        mark(args)
    else:
        lines = [line for name in args.file for line in pathlib.Path(name).read_text(encoding="utf-8").splitlines()]
        json.dump(report(lines), sys.stdout, indent=2)
        print()


if __name__ == "__main__":
    main()
