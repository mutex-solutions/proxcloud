#!/usr/bin/env python3
"""Change log fragments: the check of a pull request and the join of a release (assemble_changelog.py).

Standard library and local Git only: no network, no GitHub API.
"""
import difflib
import importlib.util
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import unittest

ROOT = Path(__file__).resolve().parents[3]
spec = importlib.util.spec_from_file_location("assemble_changelog", ROOT / ".github/scripts/assemble_changelog.py")
ac = importlib.util.module_from_spec(spec)
spec.loader.exec_module(ac)

HEAD = "# Changelog\n\nIntro.\n\n## [Unreleased]\n\n"
OLD = "## [0.1.0] - 2026-01-01\n\n### Fixed\n\n- old entry\n"
C4_HEAD = "# C4 model change log\n\nNewest first.\n\n"
C4_OLD = "## 2026-01-01: an old entry\n\n**What changed:** x.\n"


class Tree:
    """A temporary repository root with the two change logs and the given fragments."""

    def __init__(self, test, notes=None, c4=None, changelog=HEAD + OLD, c4_log=C4_HEAD + C4_OLD):
        self.tmp = tempfile.TemporaryDirectory()
        test.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name)
        self.write(ac.CHANGELOG, changelog)
        self.write(ac.C4_LOG, c4_log)
        for name, text in (notes or {}).items():
            self.write(f"{ac.FRAGMENTS}/{name}", text)
        for name, text in (c4 or {}).items():
            self.write(f"{ac.C4_FRAGMENTS}/{name}", text)

    def write(self, path, text):
        (self.root / path).parent.mkdir(parents=True, exist_ok=True)
        (self.root / path).write_text(text, encoding="utf-8")

    def read(self, path):
        return (self.root / path).read_text(encoding="utf-8")


def only_added(old, new):
    """True when new is old with lines inserted and none removed or changed."""
    ops = difflib.SequenceMatcher(None, old.splitlines(), new.splitlines(), autojunk=False).get_opcodes()
    return all(tag in ("equal", "insert") for tag, *_ in ops)


class Join(unittest.TestCase):
    def test_sections_in_fixed_order_entries_verbatim(self):
        tree = Tree(self, notes={
            "a.md": "### Security\n\n- **S.** one\n  two\n\n### Added\n\n- added a\n",
            "b.md": "\n### Fixed\n\n- fixed b\n\n  more of b\n### Added\n- added b\n\n\n",
        })
        self.assertTrue(ac.join(tree.root, "0.2.0", "2026-02-01"))
        self.assertEqual(tree.read(ac.CHANGELOG), HEAD + "## [0.2.0] - 2026-02-01\n\n"
                         "### Added\n\n- added a\n\n- added b\n\n"
                         "### Fixed\n\n- fixed b\n\n  more of b\n\n"
                         "### Security\n\n- **S.** one\n  two\n\n" + OLD)
        self.assertTrue(only_added(HEAD + OLD, tree.read(ac.CHANGELOG)))
        self.assertEqual(ac.fragments(tree.root, ac.FRAGMENTS), [], "the fragments are deleted")
        self.assertEqual(tree.read(ac.C4_LOG), C4_HEAD + C4_OLD, "no C4 fragment: the C4 log is unchanged")

    def test_empty_set_changes_nothing(self):
        tree = Tree(self)
        self.assertFalse(ac.join(tree.root, "0.2.0", "2026-02-01"))
        self.assertEqual(tree.read(ac.CHANGELOG), HEAD + OLD)
        self.assertEqual(tree.read(ac.C4_LOG), C4_HEAD + C4_OLD)

    def test_entries_written_before_the_fragments_come_first(self):
        tree = Tree(self, notes={"a.md": "### Fixed\n\n- from a fragment\n"},
                    changelog=HEAD + "### Added\n\n- by hand\n\n### Fixed\n\n- fixed by hand\n\n" + OLD)
        ac.join(tree.root, "0.2.0", "2026-02-01")
        self.assertEqual(tree.read(ac.CHANGELOG), HEAD + "## [0.2.0] - 2026-02-01\n\n### Added\n\n- by hand\n\n"
                         "### Fixed\n\n- fixed by hand\n\n- from a fragment\n\n" + OLD)

    def test_c4_entries_go_on_top_newest_date_first(self):
        tree = Tree(self, c4={"x.md": "## 2026-02-01: x\n\n**Why:** x.\n", "y.md": "## 2026-02-03: y\n\nbody y\n"})
        self.assertTrue(ac.join(tree.root, "0.2.0", "2026-02-04"))
        self.assertEqual(tree.read(ac.C4_LOG), C4_HEAD + "## 2026-02-03: y\n\nbody y\n\n## 2026-02-01: x\n\n"
                         "**Why:** x.\n\n" + C4_OLD)
        self.assertEqual(tree.read(ac.CHANGELOG), HEAD + OLD, "no CHANGELOG fragment: CHANGELOG.md is unchanged")
        self.assertEqual(ac.fragments(tree.root, ac.C4_FRAGMENTS), [])

    def test_a_bad_section_fails_and_changes_nothing(self):
        tree = Tree(self, notes={"a.md": "### Fixed\n\n- ok\n", "b.md": "### Fixes\n\n- typo in the section\n"})
        with self.assertRaisesRegex(ValueError, r"docs/changelog\.d/b\.md:1: '### Fixes' is not a section"):
            ac.join(tree.root, "0.2.0", "2026-02-01")
        self.assertEqual(tree.read(ac.CHANGELOG), HEAD + OLD)
        self.assertEqual(len(ac.fragments(tree.root, ac.FRAGMENTS)), 2)

    def test_a_candidate_keeps_the_fragments(self):
        tree = Tree(self, notes={"a.md": "### Fixed\n\n- x\n"})
        for version, date in (("0.2.0-rc.1", "2026-02-01"), ("0.2.0", "1 Feb")):
            with self.subTest(version=version), self.assertRaises(ValueError):
                ac.join(tree.root, version, date)
        self.assertEqual(len(ac.fragments(tree.root, ac.FRAGMENTS)), 1)

    def test_a_section_that_exists_is_refused(self):
        tree = Tree(self, notes={"a.md": "### Fixed\n\n- x\n"})
        with self.assertRaisesRegex(ValueError, "already has a section 0.1.0"):
            ac.join(tree.root, "0.1.0", "2026-02-01")

    def test_the_real_change_logs_only_gain_lines(self):
        """Byte-stable on the files of this tree: the release's diff of each change log is additions only."""
        tree = Tree(self, notes={"z.md": "### Fixed\n\n- **A fix.** detail\n"},
                    c4={"z.md": "## 2099-01-01: an entry\n\n**What changed:** x.\n"},
                    changelog=(ROOT / "CHANGELOG.md").read_text(encoding="utf-8"),
                    c4_log=(ROOT / ac.C4_LOG).read_text(encoding="utf-8"))
        self.assertTrue(ac.join(tree.root, "99.0.0", "2099-01-01"))
        self.assertTrue(only_added((ROOT / "CHANGELOG.md").read_text(encoding="utf-8"), tree.read(ac.CHANGELOG)))
        self.assertTrue(only_added((ROOT / ac.C4_LOG).read_text(encoding="utf-8"), tree.read(ac.C4_LOG)))
        self.assertIn("## [Unreleased]\n\n## [99.0.0] - 2099-01-01\n\n", tree.read(ac.CHANGELOG))


@unittest.skipUnless(shutil.which("git"), "local Git required")
class MergeOrder(unittest.TestCase):
    def test_entries_follow_the_commits_that_added_them(self):
        tree = Tree(self)
        env = dict(PATH=os.environ.get("PATH", os.defpath), HOME=str(tree.root), GIT_CONFIG_NOSYSTEM="1",
                   GIT_CONFIG_GLOBAL=os.devnull, GIT_AUTHOR_NAME="t", GIT_AUTHOR_EMAIL="t@example.invalid",
                   GIT_COMMITTER_NAME="t", GIT_COMMITTER_EMAIL="t@example.invalid")

        def git(*args):
            subprocess.run(("git", "-c", "core.hooksPath=/dev/null", "-c", "commit.gpgsign=false", "-C",
                            str(tree.root)) + args, env=env, check=True, capture_output=True)

        git("init", "--quiet", "-b", "main")
        git("add", ".")
        git("commit", "--quiet", "-m", "base")
        # Merged in the order c, a, b; d is written in the release pull request and not committed yet.
        for name, date in (("c", "2026-02-02"), ("a", "2026-02-02"), ("b", "2026-02-01")):
            tree.write(f"{ac.FRAGMENTS}/{name}.md", f"### Fixed\n\n- {name}\n")
            tree.write(f"{ac.C4_FRAGMENTS}/{name}.md", f"## {date}: {name}\n\n{name}\n")
            git("add", ".")
            git("commit", "--quiet", "-m", name)
        tree.write(f"{ac.FRAGMENTS}/d.md", "### Fixed\n\n- d\n")
        ac.join(tree.root, "0.2.0", "2026-02-03")
        self.assertIn("### Fixed\n\n- c\n\n- a\n\n- b\n\n- d\n\n", tree.read(ac.CHANGELOG))
        # Newest date first; within a date the newest merge first.
        self.assertEqual(tree.read(ac.C4_LOG), C4_HEAD + "## 2026-02-02: a\n\na\n\n## 2026-02-02: c\n\nc\n\n"
                         "## 2026-02-01: b\n\nb\n\n" + C4_OLD)


class Lint(unittest.TestCase):
    def problems(self, notes=None, c4=None):
        return ac.lint(Tree(self, notes=notes, c4=c4).root)

    def test_good_fragments_pass(self):
        self.assertEqual(self.problems(
            notes={"fix-a-thing.md": "### Upgrade notes\n\n- x\n\n```sh\n# a comment, not a heading\n```\n"},
            c4={"fix-a-thing.md": "## 2026-02-01: x (#1)\n\n### Review fixes (same PR)\n\n- y\n"}), [])

    def test_bad_fragments_are_named(self):
        cases = {
            "text before the first heading": {"a.md": "- an entry without a section\n"},
            "is not a section": {"a.md": "## [Unreleased]\n\n- x\n"},
            "a second time": {"a.md": "### Fixed\n\n- x\n\n### Fixed\n\n- y\n"},
            "has no entry": {"a.md": "### Fixed\n\n### Added\n\n- x\n"},
            "no entry": {"a.md": "\n"},
            "lower-case letters": {"Fix_It.md": "### Fixed\n\n- x\n"},
        }
        for message, notes in cases.items():
            with self.subTest(message):
                problems = self.problems(notes=notes)
                self.assertEqual(len(problems), 1, problems)
                self.assertIn(message, problems[0])
        for message, c4 in {"starts with '## YYYY-MM-DD: <title>'": {"a.md": "## a change\n\nx\n"},
                            "a second '#' or '##' heading": {"a.md": "## 2026-02-01: a\n\nx\n\n## 2026-02-02: b\n"}}.items():
            with self.subTest(message):
                problems = self.problems(c4=c4)
                self.assertEqual(len(problems), 1, problems)
                self.assertIn(message, problems[0])


class ListedTwice(unittest.TestCase):
    """A fragment whose entry a release already listed: a fix picked from main into a release branch and joined
    there, back on main with the forward merge while main still holds the fragment."""
    ENTRY = "- **A fix** (#1, `internal/x.go`). What it was,\n  on two lines.\n\n  *Test.* How it was shown."
    C4 = "## 2026-02-01: a fix (#1)\n\n**What changed:** x.\n\n### Review fixes (same PR)\n\n- y"

    def problems(self, changelog=HEAD + OLD, c4_log=C4_HEAD + C4_OLD, notes=None, c4=None):
        notes = {"fix-a.md": "### Fixed\n\n" + self.ENTRY + "\n"} if notes is None else notes
        return ac.lint(Tree(self, notes=notes, c4=c4 or {}, changelog=changelog, c4_log=c4_log).root)

    def test_an_entry_of_a_released_section_is_refused_in_both_change_logs(self):
        released = HEAD + "## [0.2.0] - 2026-02-02\n\n### Fixed\n\n- another\n\n" + self.ENTRY + "\n\n" + OLD
        problems = self.problems(changelog=released)
        self.assertEqual(len(problems), 1, problems)
        self.assertIn("docs/changelog.d/fix-a.md: a released section of CHANGELOG.md already holds its entry under "
                      "### Fixed", problems[0])
        # Each section of a fragment is one entry of the join: the one released is named, the new one is not.
        both = {"fix-a.md": "### Security\n\n- new\n\n### Fixed\n\n" + self.ENTRY + "\n"}
        self.assertEqual([p.split("under ")[1][:9] for p in self.problems(changelog=released, notes=both)], ["### Fixed"])
        problems = self.problems(c4_log=C4_HEAD + self.C4 + "\n\n" + C4_OLD, notes={}, c4={"fix-a.md": self.C4 + "\n"})
        self.assertEqual(len(problems), 1, problems)
        self.assertIn("docs/architecture/c4/changelog.d/fix-a.md: docs/architecture/c4/CHANGELOG.md already holds "
                      "this entry", problems[0])

    def test_a_new_entry_passes_and_so_does_the_same_text_where_nothing_is_released(self):
        self.assertEqual(self.problems(c4={"fix-a.md": self.C4 + "\n"}), [])
        # [Unreleased] holds entries written by hand that the join puts first; a candidate's section is written
        # from the fragments, which stay until the final.
        for section in ("## [Unreleased]\n\n### Fixed\n\n%s\n\n" + OLD,
                        "## [Unreleased]\n\n## [0.2.0-rc.1] - 2026-02-02\n\n### Fixed\n\n%s\n\n" + OLD):
            with self.subTest(section=section[:24]):
                self.assertEqual(self.problems(changelog="# Changelog\n\n" + section % self.ENTRY), [])
        # An entry is its whole text, on whole lines: a part of a released entry, or a longer one, is another entry.
        released = HEAD + "## [0.2.0] - 2026-02-02\n\n### Fixed\n\n" + self.ENTRY + " More.\n\n- old entry two\n"
        self.assertEqual(self.problems(changelog=released), [])
        short = {"fix-a.md": "### Fixed\n\n- old entry\n"}
        self.assertEqual(self.problems(changelog=released, notes=short), [])
        self.assertEqual(len(self.problems(changelog=released + "\n" + OLD, notes=short)), 1)

    def test_what_a_join_wrote_is_refused_when_its_fragments_come_back(self):
        notes = {"fix-a.md": "### Fixed\n\n" + self.ENTRY + "\n", "feat-b.md": "### Added\n\n- b\n\n### Fixed\n\n- c\n"}
        c4 = {"fix-a.md": self.C4 + "\n"}
        tree = Tree(self, notes=notes, c4=c4)
        self.assertEqual(ac.join(tree.root, "0.2.0", "2026-02-02"), (2, 1))
        self.assertEqual(ac.lint(tree.root), [])
        for name, text in notes.items():
            tree.write(f"{ac.FRAGMENTS}/{name}", text)
        tree.write(f"{ac.C4_FRAGMENTS}/fix-a.md", c4["fix-a.md"])
        problems = ac.lint(tree.root)
        self.assertEqual(len(problems), 4, problems)  # one per section of each fragment, and the C4 entry
        with self.assertRaises(ValueError):  # and no second join lists them again
            ac.join(tree.root, "0.2.1", "2026-02-03")


class PullRequest(unittest.TestCase):
    def problems(self, paths, author="someone", notes=None):
        return ac.pr_problems(paths, author, Tree(self, notes=notes).root)

    def test_a_product_change_needs_its_fragment(self):
        self.assertIn("no docs/changelog.d/<slug>.md", self.problems(["internal/x.go"])[0])
        # CI alone needs none, CI with the product does.
        self.assertIn("internal/x.go changes the product",
                      self.problems([".github/workflows/test.yml", "internal/x.go"])[0])
        self.assertEqual(self.problems(["internal/x.go", "docs/changelog.d/x.md"],
                                       notes={"x.md": "### Fixed\n\n- x\n"}), [])
        # A deleted fragment is not this change's fragment.
        self.assertTrue(self.problems(["internal/x.go", "docs/changelog.d/gone.md"]))

    def test_no_fragment_needed(self):
        for paths in (["docs/install.md", "README.md"], ["internal/x_test.go", "test/integration/a.go",
                      ".github/scripts/tests/test_x.py", "web/client/e2e/a.spec.ts", "docs/guide.md"],
                      [".github/workflows/test.yml", ".github/scripts/ci_changes.py", ".github/dependabot.yml"]):
            with self.subTest(paths=paths):
                self.assertEqual(self.problems(paths), [])
        self.assertEqual(self.problems(["go.mod", "go.sum"], author="dependabot[bot]"), [])

    def test_the_template_pin_pull_request_needs_none(self):
        pins, bot = "deploy/templates/images.yaml", "github-actions[bot]"
        self.assertEqual(self.problems([pins], author=bot), [])
        # The bot changing another file, or a person changing the pin file, still owes a fragment.
        self.assertIn("deploy/templates/build.sh changes the product",
                      self.problems([pins, "deploy/templates/build.sh"], author=bot)[0])
        self.assertIn(f"{pins} changes the product", self.problems([pins])[0])
        self.assertIn(f"{pins} changes the product", self.problems([pins], author="dependabot")[0])

    def test_only_a_release_edits_the_change_logs(self):
        for path in (ac.CHANGELOG, ac.C4_LOG):
            with self.subTest(path=path):
                problems = self.problems([path, "docs/changelog.d/x.md", "internal/x.go"],
                                         notes={"x.md": "### Fixed\n\n- x\n"})
                self.assertEqual(len(problems), 1, problems)
                self.assertIn(f"{path}: only a release pull request edits it", problems[0])
                self.assertTrue(self.problems([path]), "a docs-only pull request does not edit them either")
        self.assertEqual(self.problems([ac.CHANGELOG, ac.C4_LOG, "docs/releases/v0.2.0.md",
                                        "deploy/platform/platform-bom.yaml", "docs/changelog.d/x.md"]), [])

    def test_check_reads_the_pull_request_diff(self):
        tree = Tree(self, notes={"x.md": "### Fixed\n\n- x\n"})
        calls = []

        def git(*args):
            calls.append(args[0])
            return "f" * 40 if args[0] == "merge-base" else "internal/x.go\nCHANGELOG.md\n"

        env = {"EVENT_NAME": "pull_request", "BASE_SHA": "a" * 40, "HEAD_SHA": "b" * 40, "PR_AUTHOR": "x"}
        problems = ac.check(env, tree.root, git)
        self.assertEqual(calls, ["merge-base", "diff"])
        self.assertEqual(len(problems), 2, problems)
        self.assertEqual(ac.check(dict(env, HEAD_SHA=""), tree.root, git),
                         ["the pull request's diff could not be computed (ValueError)"])
        self.assertEqual(ac.check({"EVENT_NAME": "push"}, tree.root, git), [], "a push lints the fragments only")


if __name__ == "__main__":
    unittest.main(verbosity=2)
