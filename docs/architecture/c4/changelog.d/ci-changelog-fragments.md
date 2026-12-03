## 2026-12-03: change log entries are fragments, joined at the release (#625, process, no new element)

**What changed:** no container, component, relation or behaviour of the product. An entry of this change log is now a
file of its own, `docs/architecture/c4/changelog.d/<slug>.md`, in the format of
[README.md](README.md#changelog-entry-format); the release pull request of a final puts the fragments on top of this
file, newest date first, with
`.github/scripts/assemble_changelog.py join`, and deletes them. The same holds for `CHANGELOG.md` with
`docs/changelog.d/`. `test.yml`, job `rebrand-gate`, fails a pull request that edits this file without being a
release pull request, and a C4 fragment that does not start with `## YYYY-MM-DD: <title>` or holds two entries. The
previous-backend term check skips the fragments as it skips this file.

**Why:** almost every pull request added an entry on top of this file, so two open pull requests always conflicted
here, and a `merge=union` rule kept in one clone hid that locally while GitHub, which ignores `merge=` attributes,
showed the conflict (88 of the 93 merges where both sides touched it). A fragment is a new file: no two pull requests
change the same lines.

**Diagrams updated:** none; the maintenance rule in `README.md` names the fragment.
