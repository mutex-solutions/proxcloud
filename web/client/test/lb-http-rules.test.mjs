import assert from "node:assert/strict"
import test from "node:test"
import { createElement, useState } from "react"
import { renderToStaticMarkup } from "react-dom/server"
import { runnerImport } from "vite"

globalThis.window ??= { location: { search: "" } }
const options = { resolve: { alias: { "@": new URL("../src", import.meta.url).pathname } } }
const { module: { LBHTTPRules, HTTPRuleForm } } = await runnerImport("./src/pages/network/LBHTTPRules.tsx", options)
const { module: { draftOf, ruleOf, ruleProblems } } = await runnerImport("./src/pages/network/httpRules.ts", options)

const freeze = (rules) => Object.freeze(rules.map((r) => Object.freeze(r)))
const A = { host: "shop.example.org", path: "/api/import", action: "fixed", status: 503 }
const B = { host: "shop.example.org", pathPrefix: "/api", action: "forward", pool: "api" }
const C = { host: "shop.example.org", action: "forward", pool: "web" }
const ABC = freeze([A, B, C])
const many = (n) => freeze(Array.from({ length: n }, (_, i) => ({ host: `h${i}.example.org`, action: "forward", pool: "web" })))
const target = { pools: ["web", "api"], protocol: "https", hasHTTPS: true }

// The elements below one element, as the component returned them.
const all = (node) => Array.isArray(node) ? node.flatMap(all)
  : node?.props ? [node, ...all(node.props.children)] : []
const text = (node) => Array.isArray(node) ? node.map(text).join("") : node?.props ? text(node.props.children) : typeof node === "string" ? node : ""
const button = (tree, name) => all(tree).find((e) => e.props.onClick && (e.props["aria-label"] ?? text(e).trim()) === name)
// The control of one field: an input, or the select around the trigger with that id.
const control = (tree, name) => {
  const has = (e) => e.props.id?.endsWith(`-${name}`)
  return all(tree).find((e) => e.props.onChange && has(e)) ?? all(tree).find((e) => e.props.onValueChange && all(e).some(has))
}
// There is no DOM here: each step acts on what the last render returned, and its state changes render again.
function drive(Component, props, ...steps) {
  let tree, n = 0
  const Probe = () => {
    const [, again] = useState(0)
    tree = Component(props)
    const step = steps[n]
    if (step) { n++; step(tree); again(n) }
    return tree
  }
  const html = renderToStaticMarkup(createElement(Probe))
  assert.equal(n, steps.length)
  return { tree, html }
}
const list = (props, ...steps) => {
  const sent = []
  const { tree, html } = drive(LBHTTPRules, { ...target, rules: ABC, mode: "edit", onChange: (next) => sent.push(next), ...props }, ...steps)
  return { tree, html, sent, click: (name) => button(tree, name).props.onClick(), form: all(tree).find((e) => e.type === HTTPRuleForm)?.props }
}
const type = (name, value) => (tree) => control(tree, name).props.onChange({ target: { value } })
const pick = (name, value) => (tree) => control(tree, name).props.onValueChange(value)
const submit = (tree) => all(tree).find((e) => e.type === "form").props.onSubmit({ preventDefault() {} })

test("rules are listed in order with readable conditions and actions", () => {
  const { html } = list({ protocol: "http", rules: freeze([{ host: "a.example.org", action: "redirect_https" }, ...ABC]) })
  const plain = html.replace(/<[^>]+>/g, "")
  const at = ["If host is a.example.org: redirect (308) to https://a.example.org with the same path and query",
    "If host is shop.example.org and path is /api/import: answer 503 Maintenance",
    "If host is shop.example.org and path is /api or below: forward to pool api",
    "If host is shop.example.org: forward to pool web"].map((line) => plain.indexOf(line))
  assert.ok(at[0] >= 0 && at.every((x, i) => !i || x > at[i - 1]), plain)
  assert.match(plain, /first match decides/)
  assert.match(plain, /no rule goes to the listener&#x27;s own pool/)
  assert.match(plain, /query string is ignored.*not access control/)
})

test("the HTTP editor warns about the forwarded scheme before the first rule", () => {
  const warning = /X-Forwarded-Proto.*http.*default pool.*HTTPS listener/
  assert.match(list({ protocol: "http", rules: [] }).html, warning)
  assert.doesNotMatch(list({ protocol: "https" }).html, warning)
})

test("removing the middle and the last rule leaves the others as they are", () => {
  for (const mode of ["edit", "clear"]) {
    const { sent, click } = list({ mode })
    click("Remove rule 2")
    assert.deepEqual(sent[0], [A, C])
    assert.equal(sent[0][0], A)
    assert.equal(sent[0][1], C)
    click("Remove rule 3")
    assert.deepEqual(sent[1], [A, B])
    const one = list({ mode, rules: freeze([C]) })
    one.click("Remove rule 1")
    assert.deepEqual(one.sent, [[]])
  }
  assert.deepEqual(ABC, [A, B, C])
})

test("moves swap neighbours and stop at both ends", () => {
  const { tree, sent, click } = list()
  click("Move rule 2 up")
  click("Move rule 2 down")
  assert.deepEqual(sent, [[B, A, C], [A, C, B]])
  const off = ["Move rule 1 up", "Move rule 1 down", "Move rule 3 up", "Move rule 3 down"].map((name) => button(tree, name).props.disabled)
  assert.deepEqual(off, [true, false, false, true])
})

test("clear has only the remove buttons, view has none, and what cannot be edited is hidden when empty", () => {
  const names = (props) => all(list(props).tree).filter((e) => e.props.onClick).map((e) => e.props["aria-label"] ?? text(e).trim())
  assert.deepEqual(names({ mode: "clear" }), ["Remove rule 1", "Remove rule 2", "Remove rule 3"])
  assert.deepEqual(names({ mode: "view" }), [])
  assert.match(list({ mode: "view" }).html, /forward to pool api/)
  for (const mode of ["clear", "view"]) assert.equal(list({ mode, rules: [] }).html, "")
  for (const protocol of ["tcp", "tls", "udp"]) assert.equal(list({ protocol }).html, "")
  assert.deepEqual(names({ rules: [] }), ["Add rule"])
})

test("the seventeenth rule cannot be added, and sixteen can still be changed", () => {
  assert.equal(button(list({ rules: many(15) }).tree, "Add rule").props.disabled, false)
  const full = list({ rules: many(16) }, (tree) => button(tree, "Edit rule 16").props.onClick())
  assert.equal(button(full.tree, "Add rule").props.disabled, true)
  assert.equal(full.form.blocked, undefined)
  assert.doesNotMatch(list({ rules: many(16), mode: "clear" }).html, /at most/)
})

test("an edit is a draft until it is confirmed, and replaces only its own rule", () => {
  const { sent, form } = list({}, (tree) => button(tree, "Edit rule 2").props.onClick())
  assert.equal(form.rule, B)
  drive(HTTPRuleForm, form, type("host", "other.example.org"), (tree) => button(tree, "Cancel").props.onClick())
  drive(HTTPRuleForm, form, submit) // nothing changed
  drive(HTTPRuleForm, form, type("path", "api"), submit)
  assert.deepEqual(sent, [])
  drive(HTTPRuleForm, form, type("host", " Assets.Example.org "), pick("pool", "web"), submit)
  assert.deepEqual(sent, [[A, { host: "assets.example.org", pathPrefix: "/api", action: "forward", pool: "web" }, C]])
  assert.deepEqual(ABC, [A, B, C])
})

test("a new rule goes to the end, after its errors were shown at the fields", () => {
  const { sent, form } = list({}, (tree) => button(tree, "Add rule").props.onClick())
  assert.doesNotMatch(drive(HTTPRuleForm, form).html, /role="alert"/)
  const { html } = drive(HTTPRuleForm, form, submit)
  assert.deepEqual(sent, [])
  for (const [name, words] of [["host", "Enter a host name, or choose a path condition"], ["pool", "Choose a pool"]]) {
    const [, id] = html.match(new RegExp(`<p id="([^"]+-${name}-error)" role="alert"[^>]*>${words}`))
    assert.match(html, new RegExp(`aria-invalid="true"[^>]*aria-describedby="${id}[ "]`))
  }
  drive(HTTPRuleForm, form, pick("match", "prefix"), type("path", "/new"), pick("action", "fixed"), pick("status", "403"), submit)
  assert.deepEqual(sent, [[A, B, C, { pathPrefix: "/new", action: "fixed", status: 403 }]])
})

test("a list that was read again behind the dialog is not written over", () => {
  const props = { rules: ABC }
  const { sent, form } = list(props, (tree) => button(tree, "Edit rule 2").props.onClick())
  assert.equal(form.blocked, undefined)
  let now = ABC
  const sentLater = []
  const changed = drive((p) => LBHTTPRules({ ...p, rules: now }), { ...target, mode: "edit", onChange: (n) => sentLater.push(n) },
    (tree) => { button(tree, "Edit rule 2").props.onClick(); now = freeze([A, { ...B, pool: "web" }, C]) })
  const late = all(changed.tree).find((e) => e.type === HTTPRuleForm).props
  assert.match(late.blocked, /changed or removed/)
  drive(HTTPRuleForm, late, type("host", "x.example.org"), submit)
  assert.deepEqual([sent, sentLater], [[], []])
})

test("another action or condition leaves no field of the earlier one", () => {
  const draft = { ...draftOf(B), status: 503 }
  assert.deepEqual(ruleOf(draft), B)
  assert.deepEqual(ruleOf({ ...draft, action: "fixed" }), { host: B.host, pathPrefix: "/api", action: "fixed", status: 503 })
  assert.deepEqual(ruleOf({ ...draft, action: "redirect_https", match: "any" }), { host: B.host, action: "redirect_https" })
  assert.deepEqual(ruleOf({ ...draft, match: "exact", host: "" }), { path: "/api", action: "forward", pool: "api" })
})

const problems = (patch, others = [], where = target) => ruleProblems({ ...draftOf(C), ...patch }, others, where)
const label = "a".repeat(63)

test("hosts are exact ASCII names", () => {
  for (const host of ["localhost", "Shop.Example.org", "a-b.example.org", "xn--bcher-kva.example", `${label}.example.org`, `${label}.${label}.${label}.${"a".repeat(61)}`])
    assert.deepEqual(problems({ host }), {}, host)
  for (const host of ["*.example.org", "192.0.2.1", "[2001:db8::1]", "2001:db8::1", "shop.example.org:80", "shop.example.org.", "-a.example.org", "a-.example.org",
    "a..b", "b\u00fccher.example", "\u212aelvin.example", "a_b.example", "a b.example", "https://a.example", `${label}a.example`, `${label}.${label}.${label}.${"a".repeat(62)}`])
    assert.ok(problems({ host }).host, host)
})

test("paths are raw, whole and without a query", () => {
  const path = (p, match) => problems({ path: p, match }).path
  for (const p of ["/", "/api", "/a.b/_c~d-e/1", "/..a", `/${"a".repeat(199)}`]) for (const m of ["exact", "prefix"]) assert.equal(path(p, m), undefined, p)
  for (const p of ["", "api", "/a?b=1", "/a%2Fb", "/a b", "/a//b", "//", "/a/../b", "/a/.", "/..", "/\u00e9", "/a#b", " /api", "/api ", "/api\t", "/ ", `/${"a".repeat(200)}`])
    for (const m of ["exact", "prefix"]) assert.ok(path(p, m), p)
  assert.equal(path("/api/", "exact"), undefined)
  assert.ok(path("/api/", "prefix"))
  assert.equal(path("not a path", "any"), undefined)
})

test("a path with a space around it is refused in the form and never shortened", () => {
  for (const match of ["exact", "prefix"]) for (const path of [" /api", "/api "]) {
    const sent = []
    const form = { ...target, others: [], onCancel() {}, onDone: (next) => sent.push(next) }
    const { html } = drive(HTTPRuleForm, form, pick("match", match), type("path", path), pick("action", "fixed"), submit)
    assert.match(html, /-path-error" role="alert"/)
    assert.deepEqual(sent, [])
    assert.equal(ruleOf({ ...draftOf(), match, path })[match === "exact" ? "path" : "pathPrefix"], path)
  }
})

test("the dialog of a rule scrolls on a screen that is lower than the form", () => {
  const { tree } = list({}, (t) => button(t, "Add rule").props.onClick())
  const dialog = all(tree).find((e) => /overflow-y-auto/.test(e.props.className))
  assert.match(dialog?.props.className ?? "", /max-h-\[90dvh\]/)
  assert.ok(all(dialog).some((e) => e.type === HTTPRuleForm))
})

test("a second rule with the same condition is refused, whatever it does", () => {
  assert.match(problems({ host: "SHOP.example.org", action: "fixed", status: 200 }, [C]).host, /same condition/)
  assert.match(problems({ host: "", match: "prefix", path: "/x" }, [{ pathPrefix: "/x", action: "fixed", status: 200 }]).path, /same condition/)
  assert.deepEqual(problems({ match: "exact", path: "/api" }, [B, C]), {})
})

test("targets: redirects need a host, HTTP and HTTPS on 443, and a lost pool can be replaced", () => {
  const http = { ...target, protocol: "http" }
  const redirect = { action: "redirect_https" }
  assert.deepEqual(problems(redirect, [], http), {})
  assert.ok(problems(redirect).action)
  assert.ok(problems(redirect, [], { ...http, hasHTTPS: false }).action)
  assert.ok(problems({ ...redirect, host: "", match: "prefix", path: "/" }, [], http).host)
  assert.ok(problems({ action: "fixed", status: 418 }).status)

  const { html, sent, form } = list({ pools: ["web"] }, (tree) => button(tree, "Edit rule 2").props.onClick())
  assert.match(html, /Pool api is not an HTTP pool/)
  assert.match(drive(HTTPRuleForm, form).html, /role="alert"[^>]*>Pool api is not an HTTP pool/)
  drive(HTTPRuleForm, form, pick("pool", "web"), submit)
  assert.deepEqual(sent, [[A, { ...B, pool: "web" }, C]])
})

test("the redirect is offered only where it works, and nothing takes a header or raw text", () => {
  const actions = (where) => {
    const { tree, html } = drive(HTTPRuleForm, { ...target, ...where, others: [], onCancel() {}, onDone() {} })
    assert.doesNotMatch(html, /textarea|header/i)
    return all(control(tree, "action")).map((e) => e.props.value).filter((v, i) => i && v)
  }
  assert.deepEqual(actions({ protocol: "http" }), ["forward", "redirect_https", "fixed"])
  assert.deepEqual(actions({ protocol: "http", hasHTTPS: false }), ["forward", "fixed"])
  assert.deepEqual(actions({}), ["forward", "fixed"])
})
