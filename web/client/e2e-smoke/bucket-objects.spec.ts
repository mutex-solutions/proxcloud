import { expect, test } from "@playwright/test"

// An object and a folder of the same name are two rows, and a delete names exactly the one that was chosen. The session
// and the API are answered here.
const ISSUER = "http://localhost:8090/realms/proxcloud"
const API = "http://localhost:8080/api/v1"
const CORS = { "access-control-allow-origin": "*", "access-control-allow-headers": "*", "access-control-allow-methods": "*" }

test("deleting an object or a folder says what goes and sends its exact name", async ({ page }) => {
  await page.addInitScript(([key, user]) => { sessionStorage.setItem(key, user) }, [
    `oidc.user:${ISSUER}:proxcloud-ui`,
    JSON.stringify({ access_token: "at", token_type: "Bearer", scope: "openid", expires_at: Math.floor(Date.now() / 1000) + 3600, profile: { sub: "u-1", email: "pat@example.com" } }),
  ])
  const project = { id: "p1", name: "p1", status: "ENABLED", services: [{ serviceId: "s", region: "r" }] }
  const answers: Record<string, unknown> = {
    "/user": { id: "u-1", sub: "u-1", email: "pat@example.com" },
    "/project": [project],
    "/project/p1": project,
    "/init/p1": { id: "p1", menu: { items: { "object-store": { enabled: true } } } },
    "/project/p1/resource-types": [{ provider: "rustfs", resourceTypes: ["BUCKET"], serviceId: "s", region: "r" }],
    "/project/p1/cloud/b1": { id: "b1", type: "BUCKET", externalId: "photos", serviceId: "s", region: "r", projectId: "p1", data: { bucketName: "photos" } },
  }
  const deleted: unknown[] = []
  await page.route(`${ISSUER}/**`, (route) => route.fulfill({ status: 404, headers: CORS }))
  await page.route(`${API}/**`, (route) => {
    const request = route.request(), path = new URL(request.url()).pathname.slice("/api/v1".length)
    if (request.method() === "OPTIONS") return route.fulfill({ status: 204, headers: CORS })
    if (path === "/project/p1/cloud/b1/action") {
      const { action, data } = request.postDataJSON()
      if (action === "DELETE_OBJECT") deleted.push(data)
      const result = action === "LIST_OBJECTS"
        ? [{ name: "a/dir/", displayName: "dir", directory: true }, { name: "a/dir", displayName: "dir", directory: false, sizeInBytes: 1 }]
        : action === "IS_BUCKET_PUBLIC" ? false : {}
      return route.fulfill({ headers: CORS, json: { data: { result } } })
    }
    if (path in answers) return route.fulfill({ headers: CORS, json: { data: answers[path] } })
    return route.fulfill({ status: 404, headers: CORS, json: { errors: { code: 404, message: "not found" } } })
  })
  await page.goto("/p/p1/object-storage/b1")
  const dialog = page.getByRole("dialog")

  await page.getByRole("button", { name: "Delete dir", exact: true }).click()
  await expect(dialog).toContainText("This permanently deletes one object, a/dir. This cannot be undone.")
  await dialog.getByRole("button", { name: "Delete" }).click()
  await expect(page.getByText("Object deleted")).toBeVisible()

  await page.getByRole("button", { name: "Delete folder dir", exact: true }).click()
  await expect(dialog).toContainText("This permanently deletes the folder a/dir/ and everything in it. This cannot be undone.")
  await dialog.getByRole("button", { name: "Delete" }).click()
  await expect(page.getByText("Folder deleted")).toBeVisible()
  expect(deleted).toEqual([{ objectName: "a/dir" }, { objectName: "a/dir/" }])
})
