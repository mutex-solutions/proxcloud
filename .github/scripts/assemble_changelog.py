#!/usr/bin/env python3
"""Change log fragments: a pull request writes its entries into files of its own, the release joins them.

  assemble_changelog.py check             every fragment parses and holds no entry a release already listed; on a
                                          pull request (EVENT_NAME, BASE_SHA, HEAD_SHA,
                                          PR_AUTHOR) also: a change to the product adds a fragment, and only a
                                          release pull request edits CHANGELOG.md or the C4 change log
  assemble_changelog.py join X.Y.Z DATE   in the release pull request of a final: the fragments of docs/changelog.d
                                          become the section "## [X.Y.Z] - DATE" of CHANGELOG.md, those of
                                          docs/architecture/c4/changelog.d go on top of the C4 change log, and the
                                          fragments are deleted

Format, order and why not merge=union: docs/ci-release.md, "Change log fragments". Standard library only.
"""
import os
from pathlib import Path
import re
import subprocess
import sys

sys.path.insert(0, str(Path(__file__).resolve().parent))
import ci_changes as ci  # noqa: E402

ROOT = Path(__file__).resolve().parents[2]
CHANGELOG, C4_LOG = "CHANGELOG.md", "docs/architecture/c4/CHANGELOG.md"
FRAGMENTS, C4_FRAGMENTS = "docs/changelog.d", "docs/architecture/c4/changelog.d"
# The sections of a release, in the order the join writes them.
SECTIONS = ("Upgrade notes", "Added", "Changed", "Fixed", "Security")
NAME = re.compile(r"[a-z0-9][a-z0-9-]*\.md")
HEADING = re.compile(r"#{1,6} ")
C4_TITLE = re.compile(r"## (\d{4}-\d{2}-\d{2}): \S")
# Paths whose change alone needs no entry: tests, their data, the end-to-end suites and CI (.github/).
NO_ENTRY = re.compile(r"\.github/|(.*/)?(tests?|testdata|e2e[^/]*)/|.*_test\.go$|.*\.(test|spec)\.[cm]?[jt]sx?$")
# The pull request that sandbox-templates.yml opens with the workflow token: its author and the one file it pins. The
# change to the templates that the new digests come from wrote the entry.
PIN_BOT, PIN_FILES = "github-actions[bot]", {"deploy/templates/images.yaml"}


def trim(lines):
    """The lines without the blank lines at either end; every other byte kept."""
    while lines and not lines[0].strip():
        lines = lines[1:]
    while lines and not lines[-1].strip():
        lines = lines[:-1]
    return lines


def headings(lines):
    """Indexes of the Markdown headings outside fenced code."""
    found, fence = [], False
    for index, line in enumerate(lines):
        if line.lstrip().startswith("```"):
            fence = not fence
        elif not fence and HEADING.match(line):
            found.append(index)
    return found


def sections(text, where):
    """{section: body} of a fragment of CHANGELOG.md, or of its [Unreleased] section. ValueError says what is wrong."""
    lines = text.split("\n")
    marks = headings(lines)
    first = next((i for i, line in enumerate(lines) if line.strip()), None)
    if first is not None and first not in marks:
        raise ValueError(f"{where}:{first + 1}: text before the first heading; start with one of: "
                         + ", ".join("### " + s for s in SECTIONS))
    out = {}
    for n, index in enumerate(marks):
        line = lines[index]
        name = line[4:].strip() if line.startswith("### ") else None
        if name not in SECTIONS:
            raise ValueError(f"{where}:{index + 1}: {line!r} is not a section; use one of: "
                             + ", ".join("### " + s for s in SECTIONS))
        if name in out:
            raise ValueError(f"{where}:{index + 1}: ### {name} a second time")
        body = trim(lines[index + 1:marks[n + 1] if n + 1 < len(marks) else len(lines)])
        if not body:
            raise ValueError(f"{where}:{index + 1}: ### {name} has no entry")
        out[name] = "\n".join(body)
    return out


def c4_entry(text, where):
    """(date, text) of a fragment of the C4 change log: one entry, '## YYYY-MM-DD: title' and its body."""
    lines = trim(text.split("\n"))
    tops = [i for i in headings(lines) if lines[i].startswith(("# ", "## "))]
    if not lines or tops[:1] != [0] or not C4_TITLE.match(lines[0]):
        raise ValueError(f"{where}:1: an entry starts with '## YYYY-MM-DD: <title>' (docs/architecture/c4/README.md)")
    if len(tops) > 1:
        raise ValueError(f"{where}:{tops[1] + 1}: a second '#' or '##' heading; a fragment holds one entry")
    return C4_TITLE.match(lines[0]).group(1), "\n".join(lines)


def fragments(root, folder):
    path = root / folder
    return sorted(path.iterdir()) if path.is_dir() else []


def released(root):
    """(the sections of the finals in CHANGELOG.md, the C4 change log): the text a join has written. A candidate's
    section is written by hand from the fragments and may repeat them, and [Unreleased] is not released."""
    def read(name):
        path = root / name
        return path.read_text(encoding="utf-8") if path.is_file() else ""
    parts = re.split(r"(?m)^(?=## \[)", read(CHANGELOG))
    return "".join(part for part in parts if re.match(r"## \[\d+\.\d+\.\d+\]", part)), read(C4_LOG)


def listed(entry, text):
    """True when the lines of `entry` stand in `text` as whole lines, as a join copies them."""
    return f"\n{entry}\n" in f"\n{text}\n"


def lint(root):
    """What is wrong with the fragments of the tree, one line each."""
    problems = []
    notes, c4_log = released(root)
    for folder, parse in ((FRAGMENTS, sections), (C4_FRAGMENTS, c4_entry)):
        for path in fragments(root, folder):
            where = f"{folder}/{path.name}"
            if not path.is_file() or not NAME.fullmatch(path.name):
                problems.append(f"{where}: a fragment is a file <slug>.md, the slug of lower-case letters, digits and '-'")
                continue
            try:
                parsed = parse(path.read_text(encoding="utf-8"), where)
            except ValueError as error:
                problems.append(str(error))
                continue
            if not parsed:
                problems.append(f"{where}: no entry")
            # A fix picked from main into a release branch and joined there comes back with the forward merge as
            # a released section, while main still holds the fragment: the next release would list it again.
            elif folder == C4_FRAGMENTS and listed(parsed[1], c4_log):
                problems.append(f"{where}: {C4_LOG} already holds this entry; delete the fragment")
            elif folder == FRAGMENTS:
                problems += [f"{where}: a released section of {CHANGELOG} already holds its entry under "
                             f"### {name}; delete the fragment, or the section from it"
                             for name, body in parsed.items() if listed(body, notes)]
    return problems


def pr_problems(paths, author, root):
    """What a pull request that changes these paths still owes the change logs."""
    paths = set(paths)
    if any(p.startswith("docs/releases/") for p in paths):
        return []  # a release pull request writes both change logs and deletes the fragments
    problems = [f"{p}: only a release pull request edits it; write this change's entry as a fragment "
                f"({FRAGMENTS}/<slug>.md, {C4_FRAGMENTS}/<slug>.md)" for p in sorted(paths & {CHANGELOG, C4_LOG})]
    product = sorted(p for p in paths if not NO_ENTRY.match(p) and ci.classify([p])["docs_only"] != "true")
    fragment = any(p.startswith(FRAGMENTS + "/") and (root / p).is_file() for p in paths)
    exempt = author == "dependabot[bot]" or (author == PIN_BOT and paths <= PIN_FILES)
    if product and not fragment and not exempt:
        problems.append(f"{product[0]} changes the product and no {FRAGMENTS}/<slug>.md is added or changed: "
                        "add the entry of this change there")
    return problems


def check(env, root=ROOT, git=None):
    problems = lint(root)
    if env.get("EVENT_NAME") == "pull_request":
        try:
            paths = ci.pr_paths(env, git)
        except (ValueError, OSError, subprocess.CalledProcessError) as error:
            problems.append(f"the pull request's diff could not be computed ({type(error).__name__})")
        else:
            problems += pr_problems(paths, env.get("PR_AUTHOR", ""), root)
    return problems


def added_order(root, folder):
    """{file name: n}, 0 for the fragment whose add is the newest commit. Empty without Git history."""
    try:
        out = subprocess.run(["git", "-C", str(root), "log", "--no-renames", "--diff-filter=A", "--name-only",
                              "--format=", "--", folder], check=True, capture_output=True, text=True).stdout
    except (OSError, subprocess.CalledProcessError):
        return {}
    order = {}
    for line in out.splitlines():
        if line.strip():
            order.setdefault(Path(line).name, len(order))
    return order


def join(root, version, date):
    """Write the release's change logs from the fragments and delete them: (CHANGELOG fragments, C4 fragments)
    joined, or None when there was nothing to join."""
    if not re.fullmatch(r"\d+\.\d+\.\d+", version):
        raise ValueError(f"{version}: join takes the version of a final; a candidate keeps the fragments")
    if not re.fullmatch(r"\d{4}-\d{2}-\d{2}", date):
        raise ValueError(f"{date}: the date is YYYY-MM-DD")
    problems = lint(root)
    if problems:
        raise ValueError("\n".join(problems))
    notes, c4 = fragments(root, FRAGMENTS), fragments(root, C4_FRAGMENTS)
    # Merge order: the commit that added a fragment; a fragment not committed yet is the newest; then the name.
    order = added_order(root, FRAGMENTS)
    notes.sort(key=lambda p: (-order.get(p.name, -1), p.name))
    order = added_order(root, C4_FRAGMENTS)
    entries = sorted(((*c4_entry(p.read_text(encoding="utf-8"), p.name), p) for p in c4),
                     key=lambda e: (order.get(e[2].name, -1), e[2].name))
    entries.sort(key=lambda e: e[0], reverse=True)  # stable: newest date first, then newest merge

    path = root / CHANGELOG
    text = path.read_text(encoding="utf-8")
    unreleased = re.search(r"(?m)^## \[Unreleased\]\n", text)
    if not unreleased:
        raise ValueError(f"{CHANGELOG} has no '## [Unreleased]' line")
    if re.search(rf"(?m)^## \[{re.escape(version)}\]", text):
        raise ValueError(f"{CHANGELOG} already has a section {version}")
    after = re.compile(r"(?m)^## \[").search(text, unreleased.end())
    end = after.start() if after else len(text)
    # Entries written into [Unreleased] by hand before the fragments came keep their place, first in each section.
    merged = sections(text[unreleased.end():end], f"{CHANGELOG} [Unreleased]")
    for note in notes:
        for name, body in sections(note.read_text(encoding="utf-8"), f"{FRAGMENTS}/{note.name}").items():
            merged[name] = merged[name] + "\n\n" + body if name in merged else body
    if not merged and not entries:
        return None
    writes = {}
    if merged:
        section = f"## [{version}] - {date}\n\n" + "\n\n".join(f"### {s}\n\n{merged[s]}" for s in SECTIONS if s in merged)
        writes[path] = text[:unreleased.end()] + "\n" + section + ("\n\n" + text[end:] if after else "\n")
    if entries:
        log_path = root / C4_LOG
        log = log_path.read_text(encoding="utf-8")
        first = re.compile(r"(?m)^## ").search(log)
        block = "\n\n".join(entry for _, entry, _ in entries)
        writes[log_path] = (log[:first.start()] + block + "\n\n" + log[first.start():] if first
                            else log.rstrip("\n") + "\n\n" + block + "\n")
    for target, content in writes.items():
        target.write_text(content, encoding="utf-8")
    for fragment in notes + c4:
        fragment.unlink()
    return len(notes), len(c4)


def main(argv):
    command = argv[1] if len(argv) > 1 else ""
    if command == "check" and len(argv) == 2:
        problems = check(os.environ)
        for problem in problems:
            print(f"::error::{problem}")
        if not problems:
            print("change log fragments: ok")
        return 1 if problems else 0
    if command == "join" and len(argv) == 4:
        try:
            joined = join(ROOT, argv[2], argv[3])
        except ValueError as error:
            print(error, file=sys.stderr)
            return 1
        print(f"joined {joined[0]} fragment(s) into {CHANGELOG} [{argv[2]}] and {joined[1]} into {C4_LOG}; deleted them"
              if joined else "no fragment and nothing under [Unreleased]: nothing changed")
        return 0
    print(__doc__, file=sys.stderr)
    return 2


if __name__ == "__main__":
    raise SystemExit(main(sys.argv))
