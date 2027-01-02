import { execFileSync } from "node:child_process"
import { expect, test, type Page } from "@playwright/test"
import { githubSnippet, podSnippet } from "../src/pages/org/workload-snippets.ts"

const members = "/p/prj-aurora/org/members"
const details = `${members}?serviceAccount=sa_workloads`
const button = (page: Page, name: string) => page.getByRole("button", { name, exact: true })
const tab = (page: Page) => page.getByRole("tab", { name: "Workloads", exact: true })
const branch = `a'b"$(x)`
const mockSwitch = (page: Page, enabled: boolean | null) =>
  page.addInitScript((__mockWorkloadIdentity) => { Object.assign(globalThis, { __mockWorkloadIdentity }) }, enabled)

async function openGitHubForm(page: Page) {
  await button(page, "Add workload").click()
  await page.getByLabel("Workload kind").click()
  await page.getByRole("option", { name: "GitHub Actions" }).click()
  await expect(page.getByLabel("Branch")).toHaveValue("main")
  await expect(page.getByText(/Anybody who can push to this branch/)).toBeVisible()
  await page.getByLabel("Repository").fill("example/deploy")
  await page.getByLabel("Branch").fill(branch)
  await page.getByRole("dialog").getByRole("button", { name: "Add workload" }).click()
}

async function copySetup(page: Page, label: string) {
  const snippet = page.getByRole("region", { name: label, exact: true })
  await expect(snippet).toBeVisible()
  await expect(page.getByRole("dialog")).toContainText("This snippet contains no secrets.")
  await button(page, `Copy ${label}`).click()
  expect(await page.evaluate(() => navigator.clipboard.readText())).toBe(await snippet.textContent())
  expect(await page.getByRole("dialog").evaluate((el) => el.scrollWidth <= el.clientWidth)).toBe(true)
  await button(page, "Done").click()
}

test("add pod and GitHub workloads, copy setup, see a refusal, and remove a rule", async ({ page, context }) => {
  await page.setViewportSize({ width: 390, height: 844 })
  await mockSwitch(page, true)
  await context.grantPermissions(["clipboard-read", "clipboard-write"])
  await page.goto(details)
  await tab(page).click()
  await expect(page.getByText("The workflow runs on another branch.")).toBeVisible()
  await expect(page.locator('time[datetime="2026-12-30T10:30:00Z"]')).toBeVisible()
  await expect(page.locator('tr, [data-slot="data-table-card"]').filter({ hasText: "example/inventory / main" }).first()).toContainText("alice@example.com")
  await expect(page.locator('time[datetime="2026-12-29T10:00:00Z"]')).toBeVisible()
  await button(page, "Refresh").click()
  await expect(button(page, "Refresh")).toBeEnabled()
  await button(page, "Add workload").click()
  await expect(page.getByText(/Anybody who can create pods in this namespace/)).toBeVisible()
  await page.getByLabel("Cluster", { exact: true }).click()
  await page.getByRole("option", { name: /^prod \(pc-c-healthy\)/ }).click()
  await page.getByLabel("Namespace", { exact: true }).fill("jobs")
  await page.getByLabel("Kubernetes service account", { exact: true }).fill("deployer")
  await page.getByRole("dialog").getByRole("button", { name: "Add workload" }).click()
  await copySetup(page, "pod manifest")
  await expect(page.getByText("prod / jobs / deployer", { exact: true })).toBeVisible()

  await openGitHubForm(page)
  await copySetup(page, "GitHub workflow")
  await button(page, `Show setup for example/deploy / ${branch}`).click()
  await copySetup(page, "GitHub workflow")
  await openGitHubForm(page)
  await expect(page.getByRole("dialog").getByRole("alert")).toContainText("A rule for this workload already exists.")
  await button(page, "Cancel").click()

  await button(page, "Remove prod / jobs / deployer").click()
  await expect(page.getByRole("dialog")).toContainText("ends its ProxCloud tokens immediately.")
  await button(page, "Remove").click()
  await expect(page.getByText("prod / jobs / deployer", { exact: true })).toHaveCount(0)
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
})

test("Full access cannot add workloads, and switching off an account leaves its rules visible", async ({ page }) => {
  await mockSwitch(page, true)
  await page.goto(details)
  await button(page, "All service accounts").click()
  await button(page, "Actions for Build inventory").click()
  await page.getByRole("menuitem", { name: "Switch off" }).click()
  await button(page, "Switch off").click()
  await page.getByRole("link", { name: "Tokens for Build inventory" }).click()
  await tab(page).click()
  await expect(page.getByText("This service account gives no tokens while switched off.")).toBeVisible()
  await expect(page.getByText("example/inventory / main", { exact: true })).toBeVisible()
  await expect(button(page, "Add workload")).toBeDisabled()
  await expect(button(page, "Remove example/inventory / main")).toBeEnabled()

  await button(page, "All service accounts").click()
  await button(page, "New service account").click()
  await page.getByLabel("Name", { exact: true }).fill("Full account")
  await page.getByRole("radio", { name: /^Full/ }).check()
  await button(page, "Create account").click()
  await page.getByRole("link", { name: "Tokens for Full account" }).click()
  await tab(page).click()
  await expect(button(page, "Add workload")).toBeDisabled()
  await expect(page.getByText(/Full access accounts cannot have workloads/)).toBeVisible()
})

test("removing a member names the account where they only added a workload", async ({ page }) => {
  await page.goto(members)
  const actions = button(page, "Actions for alice@example.com")
  const dialog = page.getByRole("dialog")
  const review = async (menu: "first" | "last") => {
    await expect(actions).toHaveCount(2)
    await actions[menu]().click()
    await page.getByRole("menuitem", { name: "Remove" }).click()
    await expect(dialog).toContainText("Removing the member leaves both in place.")
    await expect(dialog.getByRole("link", { name: /Build inventory/ })).toBeVisible()
  }
  await review("last")
  await expect(dialog).not.toContainText("(off")
  await button(page, "Cancel").click()

  // Its workloads work again when the account is switched on, so an account that is off is named too.
  await page.getByRole("tab", { name: "Service accounts" }).click()
  await button(page, "Actions for Build inventory").click()
  await page.getByRole("menuitem", { name: "Switch off" }).click()
  await button(page, "Switch off").click()
  await expect(dialog).toHaveCount(0)
  await page.getByRole("tab", { name: "Members" }).click()
  for (const menu of ["first", "last"] as const) {
    await review(menu)
    await expect(dialog.getByRole("listitem")).toHaveText(/Build inventory \(off; its workloads work again when it is switched on\)/)
    await button(page, "Cancel").click()
  }
})

test("operator switch off leaves existing rules removable but hides empty workload tabs", async ({ page }) => {
  await page.goto(`${details}&accountTab=workloads`)
  await expect(tab(page)).toHaveAttribute("aria-selected", "true")
  await expect(page.getByText(/The operator switched off workload identity/)).toBeVisible()
  await expect(button(page, "Add workload")).toHaveCount(0)
  await button(page, "Remove example/inventory / main").click()
  await button(page, "Remove").click()
  await expect(tab(page)).toHaveCount(0)
  await expect(button(page, "New access token")).toBeVisible()
})

test("an older API without access switches never receives workload requests", async ({ page }) => {
  await mockSwitch(page, null)
  await page.goto(`${details}&accountTab=workloads`)
  await expect(button(page, "New access token")).toBeVisible()
  await expect(tab(page)).toHaveCount(0)
  const calls = await page.evaluate(() => (globalThis as { __mockCalls?: string[] }).__mockCalls ?? [])
  expect(calls).toContain("GET /init/prj-aurora")
  expect(calls.filter((call) => call.includes("/workloads"))).toEqual([])
})

// Who holds iam:manage without the right to read cloud resources gets 403 for the project's menu.
for (const known of [true, false]) {
  test(`without the project's menu: ${known ? "existing rules can be removed" : "an older API gets no workload requests"}`, async ({ page }) => {
    await page.addInitScript(() => {
      Object.assign(globalThis, { __mockFail: (call: string) => (call === "GET /init/prj-aurora" ? 403 : undefined) })
    })
    if (!known) await mockSwitch(page, null)
    await page.goto(`${details}&accountTab=workloads`)
    if (known) {
      await expect(page.getByText(/The operator switched off workload identity/)).toBeVisible()
      await button(page, "Remove example/inventory / main").click()
      await button(page, "Remove").click()
    }
    await expect(button(page, "New access token")).toBeVisible()
    await expect(tab(page)).toHaveCount(0)
    const calls = await page.evaluate(() => (globalThis as { __mockCalls?: string[] }).__mockCalls ?? [])
    expect(calls.some((call) => call.includes("/workloads"))).toBe(known)
  })
}

// Execute the YAML script blocks with local stand-ins; record what curl would send, without networking.
function curlCalls(block: string) {
  const script = block.match(/\|\n((?: {10}[^\n]*\n)+)/)?.[1].replace(/^ {10}/gm, "")
  expect(script).toBeTruthy()
  const calls = execFileSync("bash", ["-ec", String.raw`
exec 3>&1 1>/dev/null
ACTIONS_ID_TOKEN_REQUEST_URL='https://oidc.example.com/request?version=1'
ACTIONS_ID_TOKEN_REQUEST_TOKEN='example-request-token'
cat() { [[ $1 == /var/run/proxcloud/token ]] && printf '%s\n' 'example-proof'; }
jq() {
  IFS= read -r body
  case "$2" in
    .value) printf '%s\n' 'example-proof';;
    .access_token) printf '%s\n' 'example-access';;
    *) return 1;;
  esac
}
python3() { IFS= read -r body; printf '%s\n' 'example-access'; }
curl() {
  local input
  IFS= read -r -d '' input || :
  printf '%s\0' "$input" "$@" >&3
  printf '\036' >&3
  printf '%s\n' '{"value":"example-proof","access_token":"example-access"}'
}
` + script], { encoding: "utf8", input: "" })
  return calls.split("\x1e").slice(0, -1).map((record) => record.split("\0").slice(0, -1))
}

function expectExchange(call: string[], rule: { tokenUrl: string; audience: string }, proofAudience: string | null) {
  const url = call[call.indexOf("--url") + 1]
  const fields = Object.fromEntries(call.flatMap((arg, i) => {
    if (arg !== "--data-urlencode") return []
    const field = call[i + 1]
    if (field === "subject_token@-") return [["subject_token", call[0]]]
    const at = field.indexOf("=")
    return [[field.slice(0, at), field.slice(at + 1)]]
  }))
  expect(url).toBe(rule.tokenUrl)
  expect(proofAudience).toBe(rule.audience)
  expect(fields).toEqual({
    grant_type: "urn:ietf:params:oauth:grant-type:token-exchange",
    subject_token_type: "urn:ietf:params:oauth:token-type:jwt",
    subject_token: "example-proof",
    audience: rule.audience,
  })
}

test("setup snippets request and exchange a proof for the same server-supplied audience", () => {
  const rule = { id: "wi_other", audience: `issued-'"$(x)&=`, tokenUrl: "https://api.example.com/api/v1/iam/token?site=a'b$(x)" }
  const pod = podSnippet({ ...rule, namespace: "jobs", account: "deployer" })
  // The client has no YAML parser dependency; compare the manifest around its executable script block.
  expect(pod.replace(/\|\n(?: {10}[^\n]*\n)+/, "|\n          SCRIPT\n")).toBe(`apiVersion: v1
kind: Pod
metadata:
  name: proxcloud-workload
  namespace: "jobs"
spec:
  serviceAccountName: "deployer"
  automountServiceAccountToken: false
  restartPolicy: Never
  containers:
    - name: workload
      image: python:3.14-bookworm
      command: ["/bin/sh", "-ec"]
      args:
        - |
          SCRIPT
      volumeMounts:
        - name: proxcloud-identity
          mountPath: /var/run/proxcloud
          readOnly: true
  volumes:
    - name: proxcloud-identity
      projected:
        sources:
          - serviceAccountToken:
              audience: "issued-'\\"$(x)&="
              expirationSeconds: 600
              path: token
`)
  const [podExchange] = curlCalls(pod)
  const projection = pod.match(/serviceAccountToken:\n +audience: (.+)/)!
  expectExchange(podExchange, rule, JSON.parse(projection[1]))

  const github = githubSnippet({ ...rule, branch })
  expect(JSON.parse(github.match(/branches: (.+)/)![1])).toEqual([branch])
  expect(github).toMatch(/permissions:\n +id-token: write/)
  expect(github).toContain("::add-mask::")
  const [proof, githubExchange] = curlCalls(github)
  expect(proof[0]).toBe("Authorization: Bearer example-request-token\n")
  const proofUrl = new URL(proof[proof.indexOf("--url") + 1])
  expect(proofUrl.origin + proofUrl.pathname).toBe("https://oidc.example.com/request")
  expectExchange(githubExchange, rule, proofUrl.searchParams.get("audience"))
})
