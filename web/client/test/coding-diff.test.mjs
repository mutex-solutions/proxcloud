import assert from "node:assert/strict"
import { execFileSync } from "node:child_process"
import { mkdtempSync, rmSync, unlinkSync, writeFileSync } from "node:fs"
import { tmpdir } from "node:os"
import { join } from "node:path"
import { test } from "node:test"
import { diffFiles, diffPage, visibleText } from "../src/pages/coding/diff.ts"
import { reasonText } from "../src/pages/coding/reasons.ts"

test("reads the strict git patch format without treating file text as headers", (t) => {
  const cwd = mkdtempSync(join(tmpdir(), "coding-diff-"))
  t.after(() => rmSync(cwd, { recursive: true }))
  const git = (...args) => execFileSync("git", args, { cwd, encoding: "utf8",
    env: { ...process.env, GIT_CONFIG_GLOBAL: "/dev/null", GIT_CONFIG_NOSYSTEM: "1" },
  })
  const write = (name, text) => writeFileSync(join(cwd, name), text)
  git("init", "-q")
  write("changed with spaces", "keep\nbefore\nend\n")
  write("deleted", "gone\n")
  write("mode", "unchanged\n")
  git("add", ".")
  const base = git("write-tree").trim()
  write("added\u202Etext", "new file\n")
  write("changed with spaces", "keep\nafter\u2028diff --git not a file\nend")
  unlinkSync(join(cwd, "deleted"))
  git("add", "-A")
  git("update-index", "--chmod=+x", "mode")
  const patch = git("-c", "core.quotePath=false", "diff", "--cached", "--no-renames", "--no-color", "--no-ext-diff", "--no-textconv", "--full-index", base)
  const files = diffFiles(patch)
  assert.equal(files.length, 4)
  const [added, changed, deleted, mode] = files.map((file) => diffPage(patch, file).rows)
  assert.deepEqual(added.at(-1), { text: "new file", next: 1, sign: "+" })
  assert.ok(changed.some((r) => r.old === 1 && r.next === 1 && r.text === "keep"))
  assert.ok(changed.some((r) => r.old === 2 && r.sign === "-" && r.text === "before"))
  assert.ok(changed.some((r) => r.next === 2 && r.sign === "+" && r.text === "after\u2028diff --git not a file"))
  assert.equal(changed.at(-1)?.text, "\\ No newline at end of file")
  assert.deepEqual(deleted.at(-1), { text: "gone", old: 1, sign: "-" })
  assert.deepEqual(mode.map((r) => r.text), ["old mode 100644", "new mode 100755"])
  assert.equal(visibleText("\u001B\u202E\u200B\u034F\u{E0001}\t"), "⟦U+001B⟧⟦U+202E⟧⟦U+200B⟧⟦U+034F⟧⟦U+E0001⟧\t")
})

test("bounds each page even with a very long line, without losing text or numbering", () => {
  const long = "x".repeat(4094) + "😀" + "y".repeat(150_000)
  const patch = `diff --git a/f b/f\n@@ -0,0 +1,2 @@\n+${long}\n+last\n`
  const [file] = diffFiles(patch)
  let page = diffPage(patch, file)
  const rows = [...page.rows]
  assert.ok(page.nextPage)
  while (page.nextPage) {
    page = diffPage(patch, file, page.nextPage)
    assert.ok(page.rows.length <= 200)
    rows.push(...page.rows)
  }
  assert.equal(rows.slice(1, -1).map((r) => r.text).join(""), long)
  assert.equal(rows[1].text, "x".repeat(4094))
  assert.equal(rows[1].next, 1)
  assert.equal(rows.at(-1)?.next, 2)
})

test("every documented reason says what to do", () => {
  const codes = "no_room quota key_gone repository_gone branch_gone template_gone sandbox_failed patch_conflict suspended permission_lost coding_disabled start_lost sandbox_ended time_limit agent_failed interrupted binary mode name collision twice too-large too-many format secret".split(" ")
  for (const code of codes) {
    const text = reasonText(code)
    assert.ok(text.split(". ").length >= 2, code)
    assert.ok(!text.startsWith("The run ended with reason"), code)
  }
  assert.match(reasonText("unknown_code"), /reason unknown_code/)
})
