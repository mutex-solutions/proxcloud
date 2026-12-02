#!/usr/bin/env python3
"""Read `go test -json` on stdin: print a failure when it happens and the 20 slowest tests at the end.

  go test -json ... 2>&1 | python3 .github/scripts/go_test_report.py [--expect "TestA TestB"]

Exit 1 when a test, a package or a build failed, when no test passed, or when a test named in --expect did not
pass (skipped, failed or not run): a -run / -skip pair that matches nothing then fails instead of passing with
"no tests to run". The output of a passing test is not printed, as without -json. Standard library only.
"""
import argparse
import json
import sys


def main(argv=None, stream=sys.stdin, out=sys.stdout):
    parser = argparse.ArgumentParser()
    parser.add_argument("--expect", action="append", default=[], help="top-level tests that must pass")
    expect = {name for words in parser.parse_args(argv).expect for name in words.split()}
    logs, results, failed = {}, {}, False  # logs: (package, test) -> lines; results: (package, test) -> (action, s)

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
        elif action == "output":
            logs.setdefault((package, test), []).append(event.get("Output", ""))
        elif action in ("pass", "fail", "skip") and test:
            if "/" not in test:
                results[(package, test)] = (action, event.get("Elapsed", 0.0))
            if action == "fail":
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

    by_action = {a: sorted(k for k, (r, _) in results.items() if r == a) for a in ("pass", "skip", "fail")}
    out.write("20 slowest tests:\n")
    for (package, test), (action, elapsed) in sorted(results.items(), key=lambda kv: -kv[1][1])[:20]:
        out.write(f"  {elapsed:8.1f}s  {action:4}  {package} {test}\n")
    out.write(f"passed {len(by_action['pass'])}, skipped {len(by_action['skip'])}, failed {len(by_action['fail'])}\n")
    for action, title in (("pass", "Passed tests"), ("skip", "Skipped tests, with their output")):
        out.write(f"::group::{title} ({len(by_action[action])})\n")
        for package, test in by_action[action]:
            out.write(f"{package} {test}\n")
            if action == "skip":
                out.write("".join(l for l in logs.pop((package, test), []) if not l.startswith("=== ")))
        out.write("::endgroup::\n")
    passed = {test for _, test in by_action["pass"]}
    if not passed:
        failed = True
        out.write("::error title=No test passed::no test ran and passed: a -run / -skip pattern that matches nothing\n")
    for name in sorted(expect - passed):
        failed = True
        out.write(f"::error title=Expected test did not pass::{name} is in this job's expected list and did not pass (skipped, failed or not run)\n")
    if expect:
        out.write(f"expected {len(expect)}, passed {len(expect & passed)} of them\n")
    return 1 if failed else 0


if __name__ == "__main__":
    sys.exit(main())
