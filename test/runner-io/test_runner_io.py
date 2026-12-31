import contextlib
import io
import json
import pathlib
import tempfile
import unittest
from unittest import mock

import runner_io

MIB = 1 << 20


def stat(read, written, discarded=0, fields=17):
    row = [0] * fields
    for index, value in ((2, read), (6, written), (13, discarded)):
        if index < fields:
            row[index] = value // 512
    return " ".join(map(str, row))


class FakeSys(unittest.TestCase):
    """dm-3 (a thin pool) on partitions of sda and sdb; dm-4 on dm-3. Parents repeat the bytes of the disks."""

    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = pathlib.Path(tmp.name)
        self.sys = self.root / "sys"
        for disk in ("sda", "sdb"):
            part = self.sys / "devices" / disk / (disk + "3")
            part.mkdir(parents=True)
            (part / "partition").write_text("3\n")
        for name, below in (("dm-3", ("sda/sda3", "sdb/sdb3")), ("dm-4", ("dm-3",))):
            (self.sys / "devices" / name / "slaves").mkdir(parents=True)
            for target in below:
                (self.sys / "devices" / name / "slaves" / target.split("/")[-1]).symlink_to(self.sys / "devices" / target)
        (self.sys / "class/block").mkdir(parents=True)
        for name in ("sda", "sdb", "dm-3", "dm-4", "sda/sda3"):
            (self.sys / "class/block" / name.split("/")[-1]).symlink_to(self.sys / "devices" / name)
        self.set("dm-3", 900 * MIB, 900 * MIB)
        self.set("dm-4", 900 * MIB, 900 * MIB)
        (self.root / "boot").write_text("boot-1\n")
        self.file = self.root / "run.jsonl"

    def set(self, disk, *counters, **kw):
        (self.sys / "devices" / disk / "stat").write_text(stat(*counters, **kw))

    def mark(self, run, phase, point, *more):
        runner_io.main(["mark", str(self.file), "--run", run, "--phase", phase, "--point", point, "--workload", "go-build", "--store", "thin",
                        "--dev", "dm-4", "--dev", "sda3", "--settle", "0", "--sys", str(self.sys), "--boot-id", str(self.root / "boot"), *more])

    def report(self):
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            runner_io.main(["report", str(self.file)])
        return {row["phase"]: row for row in json.loads(out.getvalue())}

    def test_each_disk_is_counted_once_and_reads_apart_from_writes(self):
        self.set("sda", 100 * MIB, 10 * MIB)
        self.set("sdb", 0, 0)
        self.mark("1", "clone", "start")
        self.set("sda", 103 * MIB, 15 * MIB, 2 * MIB)
        self.set("sdb", 1 * MIB, 5 * MIB)
        self.mark("1", "clone", "end")
        metrics = self.report()["clone"]["metrics"]
        for key, want in (("read", 4), ("written", 10), ("discarded", 2)):
            self.assertEqual(metrics["host." + key]["median"], want * MIB)
            self.assertEqual(metrics[f"host.{key}.minus-baseline"], {"known": 0, "unknown": 1})  # no baseline was measured

    def test_reset_reboot_and_missing_counters_are_unknown(self):
        self.set("sda", 9 * MIB, 9 * MIB, fields=11)  # no discard fields
        self.set("sdb", 9 * MIB, 9 * MIB, fields=11)
        self.mark("reset", "clone", "start")
        self.set("sda", 1 * MIB, 10 * MIB, fields=11)
        self.mark("reset", "clone", "end")
        self.mark("reboot", "clone", "start")
        (self.root / "boot").write_text("boot-2\n")
        self.mark("reboot", "clone", "end")
        metrics = self.report()["clone"]["metrics"]
        self.assertEqual(metrics["host.read"], {"known": 0, "unknown": 2})
        self.assertEqual(metrics["host.written"], {"known": 1, "unknown": 1, "median": MIB, "p95": MIB})
        self.assertEqual(metrics["host.discarded"], {"known": 0, "unknown": 2})

    def test_times_leave_out_the_waits_of_start_and_end(self):
        self.set("sda", 0, 0)
        self.set("sdb", 0, 0)
        clock = [1000.0]
        with mock.patch.object(runner_io.time, "time", lambda: clock[0]), \
                mock.patch.object(runner_io.time, "sleep", lambda seconds: clock.__setitem__(0, clock[0] + seconds)):
            self.mark("1", "job", "start", "--settle", "60")  # returns at 1060: time zero
            clock[0] = 1100.0
            self.mark("1", "job", "online")
            clock[0] = 1160.0
            self.mark("1", "job", "end", "--settle", "60")  # called at 1160, reads the counters at 1220
        metrics = self.report()["job"]["metrics"]
        self.assertEqual((metrics["seconds.online"]["median"], metrics["seconds"]["median"]), (40, 100))
        self.assertEqual([json.loads(line)["sampled"] for line in self.file.read_text().splitlines()], [1060, 1100, 1220])

    def test_vm_status_is_recorded(self):
        self.set("sda", 0, 0)
        self.set("sdb", 0, 0)
        status = self.root / "status.json"
        status.write_text('{"vmid":105,"uptime":40,"diskread":7,"diskwrite":8,"name":"runner"}')
        self.mark("1", "job", "agent-up", "--vm-status", str(status), "--at", "2027-01-05T10:00:00Z")
        row = json.loads(self.file.read_text())
        self.assertEqual((row["vm"], row["at"], "host" in row), ({"vmid": 105, "uptime": 40, "read": 7, "written": 8}, 1799143200.0, False))


class Report(unittest.TestCase):
    """The recorded samples: job runs 1 to 3 and a failed and an unfinished one, and one idle day of two pools."""

    @classmethod
    def setUpClass(cls):
        lines = pathlib.Path(__file__).with_name("samples.jsonl").read_text().splitlines()
        cls.rows = {row["phase"]: row for row in runner_io.report(lines)}

    def test_jobs(self):
        job = self.rows["job"]
        self.assertEqual((job["workload"], job["store"], job["finished"], job["failed"], job["incomplete"]), ("go-build", "thin", 3, 1, 1))
        metrics = job["metrics"]
        self.assertEqual(metrics["host.written"], {"known": 3, "unknown": 0, "median": 5000, "p95": 9000})
        # Only run 1 has a baseline: 10 bytes a second over its 100 seconds.
        self.assertEqual(metrics["host.written.minus-baseline"], {"known": 1, "unknown": 2, "median": 3000, "p95": 3000})
        # Run 2's guest restarted and run 3 has one sample.
        self.assertEqual(metrics["guest.written"], {"known": 1, "unknown": 2, "median": 700, "p95": 700})
        self.assertEqual(metrics["seconds"], {"known": 3, "unknown": 0, "median": 100, "p95": 140})
        self.assertEqual(metrics["seconds.online"], {"known": 2, "unknown": 0, "median": 45, "p95": 50})

    def test_idle_pools_are_reported_per_day(self):
        idle = self.rows["idle-pool"]
        self.assertEqual(idle["bytesPer"], "pool-day")
        self.assertEqual(idle["metrics"]["host.written"]["median"], 24000)  # 4000 bytes in 2 hours, 2 pools

    def test_four_jobs_at_once(self):
        def row(point, at, **more):
            return json.dumps({"run": "4x", "phase": "job", "point": point, "workload": "go-build", "store": "thin", "count": 4, "at": at, "sampled": at, "boot": "b1", **more})

        def vm(point, at, n, uptime, read, written):
            return row(point, at, vm={"vmid": 105 + n, "uptime": uptime, "read": read, "written": written})

        lines = [row("start", 0, host={"nvme0n1": {"read": 0, "written": 0, "discarded": 0}})]
        lines += [vm("first-step", 40 + n, n, 20, 10, 100) for n in range(4)]
        lines += [vm("job-done", 90 + n, n, 70, 10 + 100 * (n + 1), 100 + 1000 * (n + 1)) for n in range(4)]
        lines += [row("end", 120, host={"nvme0n1": {"read": 4000, "written": 8000, "discarded": 0}})]
        metrics = runner_io.report(lines)[0]["metrics"]
        for key, want in (("guest.read", 250), ("guest.written", 2500), ("host.written", 2000), ("seconds.first-step", 40), ("seconds.job-done", 90)):
            self.assertEqual(metrics[key], {"known": 1, "unknown": 0, "median": want, "p95": want}, key)
        # Three of the four VMs is not the run's total.
        self.assertEqual(runner_io.report([line for line in lines if '"vmid": 108' not in line])[0]["metrics"]["guest.read"], {"known": 0, "unknown": 1})

    def test_a_point_is_recorded_once(self):
        vm = '{"run":"1","phase":"job","point":"job-done","vm":{"vmid":105}}'
        for line in ('{"run":"1","phase":"job","point":"start"}', '{"run":"1","phase":"job","point":"online"}', vm):
            with self.assertRaisesRegex(ValueError, "recorded twice"):
                runner_io.load([line, line])
        runner_io.load([vm, vm.replace("105", "106")])


if __name__ == "__main__":
    unittest.main()
