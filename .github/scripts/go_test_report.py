#!/usr/bin/env python3
"""Read `go test -json` on stdin: print a failure when it happens and the 20 slowest tests at the end.

  go test -json ... 2>&1 | python3 .github/scripts/go_test_report.py [--expect "TestA TestB"] [--no-skip TEXT]

Exit 1 when a test, a package or a build failed, when no test passed, or when a test named in --expect did not
pass (skipped, failed or not run) or a subtest of it skipped: a -run / -skip pair that matches nothing, or a test
whose subtests all skip, then fails instead of passing. It also exits 1 when a test or subtest skipped with TEXT of
--no-skip in its output: a job that provides what those tests ask for must run them all, the ones added later too. A test's time is its wall time from start to end, which
for a test with parallel subtests is more than go test's own Elapsed. The output of a passing test is not
printed, as without -json. Standard library only.
"""
import argparse
from datetime import datetime
import json
import sys


def when(event):
    try:
        return datetime.fromisoformat(event["Time"])
    except (KeyError, TypeError, ValueError):
        return None


def main(argv=None, stream=sys.stdin, out=sys.stdout):
    parser = argparse.ArgumentParser()
    parser.add_argument("--expect", action="append", default=[], help="top-level tests that must pass")
    parser.add_argument("--no-skip", help="no test may skip with this text in its output")
    args = parser.parse_args(argv)
    expect = {name for words in args.expect for name in words.split()}
    logs, results, failed = {}, {}, False  # logs: (package, test) -> lines; results: (package, test) -> (action, s)
    started, skips = {}, {}  # (package, test) -> start time; (package, test or subtest) -> its lines, when it skipped

    def flush(package, prefix=None):
        # Print and drop the lines of the tests of package under prefix (None: the whole package).
        for key in sorted(k for k in logs if k[0] == package and (prefix is None or k[1] == prefix or k[1].startswith(prefix + "/"))):
            out.write("".join(logs.pop(key)))

    for line in stream:
        try:
            event = json.loads(line)
        except ValueError:
            out.write(line)  # the go command's own lines
            continue
        action, package, test = event.get("Action"), event.get("Package", ""), event.get("Test", "")
        if action == "build-output":
            out.write(event.get("Output", ""))
        elif action == "build-fail":
            failed = True
        elif action == "run" and test:
            started[(package, test)] = when(event)
        elif action == "output":
            logs.setdefault((package, test), []).append(event.get("Output", ""))
        elif action in ("pass", "fail", "skip") and test:
            start, end = started.get((package, test)), when(event)
            elapsed = max(event.get("Elapsed", 0.0), (end - start).total_seconds() if start and end else 0.0)
            if "/" not in test:
                results[(package, test)] = (action, elapsed)
            if action == "skip":
                skips[(package, test)] = logs.pop((package, test), [])
            elif action == "fail":
                failed = True
                out.write(f"::error title=FAIL {test}::{package} {test} failed after {event.get('Elapsed', 0.0):.1f}s\n")
                flush(package, test)
            elif action == "pass":
                for key in [k for k in logs if k[0] == package and (k[1] == test or k[1].startswith(test + "/"))]:
                    del logs[key]
        elif action in ("pass", "fail", "skip"):
            if action == "fail":
                failed = True
                out.write(f"::error title=FAIL {package}::{package} failed\n")
                flush(package)  # the package's own lines and every test that never ended (a panic, a timeout)
            else:
                logs.pop((package, ""), None)
            out.write(f"{ {'pass': 'ok  ', 'fail': 'FAIL', 'skip': '?   '}[action]}\t{package}\t{event.get('Elapsed', 0.0):.1f}s\n")

    by_action = {a: sorted(k for k, (r, _) in results.items() if r == a) for a in ("pass", "fail")}
    out.write("20 slowest tests:\n")
    for (package, test), (action, elapsed) in sorted(results.items(), key=lambda kv: -kv[1][1])[:20]:
        out.write(f"  {elapsed:8.1f}s  {action:4}  {package} {test}\n")
    skipped_tests = sum("/" not in test for _, test in skips)
    out.write(f"passed {len(by_action['pass'])}, skipped {skipped_tests} and {len(skips) - skipped_tests} subtests, "
              f"failed {len(by_action['fail'])}\n")
    out.write(f"::group::Passed tests ({len(by_action['pass'])})\n")
    out.write("".join(f"{package} {test}\n" for package, test in by_action["pass"]))
    out.write("::endgroup::\n")
    out.write(f"::group::Skipped tests and subtests, with their output ({len(skips)})\n")
    for (package, test), lines in sorted(skips.items()):
        out.write(f"{package} {test}\n" + "".join(l for l in lines if not l.startswith("=== ")))
    out.write("::endgroup::\n")
    skipped_inside = {test.split("/")[0] for _, test in skips if "/" in test}
    passed = {test for _, test in by_action["pass"]}
    if not passed:
        failed = True
        out.write("::error title=No test passed::no test ran and passed: a -run / -skip pattern that matches nothing\n")
    for name in sorted(expect - (passed - skipped_inside)):
        failed = True
        why = "a subtest of it skipped" if name in passed else "it did not pass (skipped, failed or not run)"
        out.write(f"::error title=Expected test did not pass::{name} is in this job's expected list and {why}\n")
    for (package, test), lines in sorted(skips.items()):
        if args.no_skip and args.no_skip in "".join(lines):
            failed = True
            out.write(f"::error title=Test skipped::{package} {test} skipped and asks for {args.no_skip}, which this job provides\n")
    if expect:
        out.write(f"expected {len(expect)}, passed {len(expect & (passed - skipped_inside))} of them with no subtest skipped\n")
    return 1 if failed else 0


if __name__ == "__main__":
    sys.exit(main())
