import { expect, test } from "@playwright/test"

// A cluster's load balancer on the mock app: prj-aurora's prod runs the controller in default mode with NGINX Gateway
// Fabric on; its balancer, on two appliances, carries three Services (one ends TLS with a Secret's certificate, one
// is UDP) and refuses a fourth. staging has no controller.
const SITE = "/p/prj-aurora"

test("the cluster page says which Services get a public address, what it costs, and shows the balancer", async ({ page }) => {
  await page.goto(`${SITE}/kubernetes/res-pc-c-healthy`)
  const block = page.getByTestId("k8s-lb")
  await expect(block.getByTestId("k8s-lb-mode")).toContainText("get a public address of the platform's load balancer")
  await expect(block.getByTestId("k8s-lb-mode")).toContainText("proxcloud.io/internal")
  await expect(block.getByTestId("k8s-lb-cost")).toContainText("two appliance VMs, billed as servers")
  await expect(block.getByTestId("k8s-lb-cost")).toContainText("each Gateway takes a public address")
  await expect(block.getByTestId("k8s-lb-controller")).toContainText("last reported")
  await expect(block.getByText("VM 311")).toBeVisible()
  await expect(block.getByText("holds the address")).toHaveCount(1)
  const web = block.getByRole("row").filter({ hasText: "shop/web" })
  await expect(web).toContainText("203.0.113.21")
  await expect(web).toContainText("443/HTTPS")
  await expect(web).toContainText("3 of 3 up")
  // A port that ends TLS names the Secret its certificate came from, and when that certificate expires.
  await expect(web.getByTestId("k8s-lb-cert")).toContainText("Secret shop/shop-tls (shop.example.com), expires")
  await expect(web.getByTestId("k8s-lb-cert")).toContainText("Expires in 1")
  // Policy Local: only the worker with a pod answers the health port.
  await expect(block.getByRole("row").filter({ hasText: "nginx-gateway/public-gateway-nginx" })).toContainText("1 of 3 up")
  const gw = block.getByRole("row").filter({ hasText: "nginx-gateway/public-gateway-nginx" })
  await expect(gw).toContainText("80/TCP, 443/UDP")
  await expect(gw.getByTestId("k8s-lb-cert")).toHaveCount(0)
  // Its UDP port is checked on the Service's health port (policy Local): the note on the datagram check is not for it.
  await expect(gw.getByTestId("k8s-lb-udp-check")).toHaveCount(0)
  // A UDP port is served, its workers are checked, and the row says what the check cannot see.
  const dns = block.getByRole("row").filter({ hasText: "infra/dns" })
  await expect(dns).toContainText("203.0.113.23")
  await expect(dns).toContainText("53/UDP")
  await expect(dns).toContainText("2 of 3 up")
  await expect(dns.getByTestId("k8s-lb-udp-check")).toContainText("a closed port may not be seen under traffic")
  await expect(block.getByRole("row").filter({ hasText: "infra/sigtran" })).toContainText("ProtocolNotSupported")
  // The controller speaks the platform's protocol: nothing asks for an update.
  await expect(block.getByTestId("k8s-lb-old-controller")).toHaveCount(0)

  await block.getByRole("button", { name: "Open the load balancer" }).click()
  await expect(page.getByTestId("lb-cluster")).toContainText("Services of Kubernetes cluster pc-c-healthy")
  await expect(page.getByTestId("lb-cluster").getByRole("row").filter({ hasText: "shop/web" })).toContainText("203.0.113.21")
  // The balancer's own page reads the same members: the UDP Service's workers and their health, the port that ends
  // TLS by its protocol. The certificate's Secret is the cluster page's to name.
  await expect(page.getByTestId("lb-cluster").getByRole("row").filter({ hasText: "infra/dns" })).toContainText("53/UDP")
  await expect(page.getByTestId("lb-cluster").getByRole("row").filter({ hasText: "infra/dns" })).toContainText("2 of 3 up")
  await expect(page.getByTestId("lb-cluster").getByRole("row").filter({ hasText: "shop/web" })).toContainText("443/HTTPS")
  await expect(page.getByTestId("lb-cluster").getByTestId("k8s-lb-cert")).toHaveCount(0)
  // Made by the cluster: nothing here edits or deletes it; the appliances can still be replaced.
  await expect(page.getByRole("button", { name: "Delete" })).toHaveCount(0)
  await expect(page.getByRole("button", { name: "Save configuration" })).toHaveCount(0)
  await expect(page.getByRole("button", { name: "Add pool" })).toHaveCount(0)
  await expect(page.getByTestId("lb-appliances").getByRole("button", { name: "Replace appliances" })).toBeEnabled()

  await page.getByRole("link", { name: "cluster pc-c-healthy" }).click()
  await expect(page.getByTestId("k8s-lb")).toBeVisible()
})

test("a cluster whose controller is the one of an earlier release says what it does not serve and how to get it", async ({ page }) => {
  await page.addInitScript(() => {
    ;(globalThis as { __mockLBControllerProtocol?: number }).__mockLBControllerProtocol = 1
  })
  await page.goto(`${SITE}/kubernetes/res-pc-c-healthy`)
  const old = page.getByTestId("k8s-lb-old-controller")
  await expect(old).toContainText("protocol 1 of 2")
  await expect(old).toContainText("A Service with a UDP port is refused")
  await expect(old).toContainText("no TLS from a Secret")
  await expect(old).toContainText("Apply the platform update on this page")
  await expect(old).toContainText("chart 0.1.19 or later")
  await expect(old).toContainText("If the page offers no update, ask your operator")
  // The update can change what is served.
  await expect(old).toContainText('one that carries proxcloud.io/lb-internal with a value other than "false" loses its public address')
  await expect(old).toContainText("one whose proxcloud.io/lb-tls-secret names no usable Secret stays as it is served")
  await expect(old).toContainText("proxcloud.io/lb-certificate")
  await expect(old).toContainText("passes traffic through without TLS")
  await expect(old).not.toContainText("changes no Service")
})

test("the cluster page lists the addresses the cluster keeps and releases one after a confirmation", async ({ page }) => {
  await page.goto(`${SITE}/kubernetes/res-pc-c-healthy`)
  const kept = page.getByTestId("k8s-lb-kept")
  await expect(kept).toContainText("still billed and counted in your quota")
  await expect(kept).toContainText("spec.loadBalancerIP")
  await expect(kept.getByText("203.0.113.30")).toBeVisible()
  await expect(kept.getByText("203.0.113.31")).toBeVisible()
  // No Service is on a kept address: it is in no row of the Services.
  await expect(page.getByTestId("k8s-lb").getByRole("row").filter({ hasText: "203.0.113.30" })).toHaveCount(0)

  // Cancel changes nothing.
  await kept.getByRole("button", { name: "Release 203.0.113.30" }).click()
  await expect(page.getByRole("dialog")).toContainText("goes back to the pool and stops being billed")
  await page.getByRole("dialog").getByRole("button", { name: "Cancel" }).click()
  await expect(kept.getByText("203.0.113.30")).toBeVisible()

  await kept.getByRole("button", { name: "Release 203.0.113.30" }).click()
  await page.getByRole("dialog").getByRole("button", { name: "Release address" }).click()
  await expect(page.getByText("203.0.113.30 is being released")).toBeVisible()
  await expect(kept.getByText("203.0.113.30")).toHaveCount(0)
  await expect(kept.getByText("203.0.113.31")).toBeVisible()
})

test("the load balancer list names the cluster a balancer belongs to", async ({ page }) => {
  await page.goto(`${SITE}/load-balancers`)
  await expect(page.getByRole("row", { name: /k8s-5e1f0a2b3c4d/ })).toContainText("Kubernetes cluster pc-c-healthy")
  await expect(page.getByRole("row", { name: /web-lb/ })).not.toContainText("Kubernetes cluster")
})

test("adding NGINX Gateway Fabric to a cluster in default mode says each Gateway takes a public address", async ({ page }) => {
  await page.goto(`${SITE}/kubernetes/res-pc-c-healthy`)
  await page.getByRole("button", { name: "Manage add-ons" }).click()
  await expect(page.getByRole("dialog").getByTestId("ngf-public-address")).toContainText("each Gateway takes a public address")
})

test("a cluster without the controller keeps its private addresses and says so", async ({ page }) => {
  await page.goto(`${SITE}/kubernetes/res-pc-c-stuck`)
  await expect(page.getByTestId("k8s-lb-mode")).toContainText("not offered on this cluster")
  await expect(page.getByTestId("k8s-lb-cost")).toHaveCount(0)
  await expect(page.getByTestId("k8s-lb-controller")).toHaveCount(0)
  await page.getByRole("button", { name: "Manage add-ons" }).click()
  await expect(page.getByRole("dialog").getByTestId("ngf-public-address")).toHaveCount(0)
})

// A release that changes only the load balancer controller (v0.11.1's candidates did): the cluster is on the
// provider's platform version, so there is no version to compare, and the page offers the update all the same and
// says what it changes. The mock's __mockLBControllerUpdate stands for the server's lb_controller_update.
test("a cluster on the platform's version is offered the update of its load balancer controller alone", async ({ page }) => {
  await page.goto(`${SITE}/kubernetes/res-pc-c-healthy`)
  await expect(page.getByTestId("k8s-lb")).toBeVisible()
  await expect(page.getByTestId("k8s-platform-update")).toHaveCount(0)

  await page.addInitScript(() => {
    ;(globalThis as { __mockLBControllerUpdate?: boolean }).__mockLBControllerUpdate = true
  })
  await page.goto(`${SITE}/kubernetes/res-pc-c-healthy`)
  const offer = page.getByTestId("k8s-platform-update")
  await expect(offer).toContainText("The update changes the load balancer controller only: no machine is replaced.")
  // No version moves: the offer names none.
  await expect(offer).not.toContainText("→")
  // A cluster without the controller is offered nothing for it.
  await page.goto(`${SITE}/kubernetes/res-pc-c-stuck`)
  await expect(page.getByRole("button", { name: "Delete" })).toBeVisible()
  await expect(page.getByTestId("k8s-platform-update")).toHaveCount(0)

  await page.goto(`${SITE}/kubernetes/res-pc-c-healthy`)
  await offer.getByRole("button", { name: "Apply platform update" }).click()
  const dialog = page.getByRole("dialog")
  await expect(dialog).toContainText("Updates the load balancer controller only: no machine is replaced.")
  await expect(dialog).toContainText("the addresses that are served keep answering")
  await expect(dialog).not.toContainText("worker nodes are replaced")
  await dialog.getByRole("button", { name: "Apply update" }).click()
  await expect(page.getByText("Platform update started")).toBeVisible()
  await expect(page.getByTestId("k8s-platform-update")).toHaveCount(0)
})

test("a controller-only confirmation cannot accept a new or unknown provider chart", async ({ page }) => {
  await page.addInitScript(() => {
    ;(globalThis as { __mockLBControllerUpdate?: boolean }).__mockLBControllerUpdate = true
  })
  const offer = page.getByTestId("k8s-platform-update")
  const dialog = page.getByRole("dialog")
  for (const pin of ["0.3.4", ""]) {
    await page.goto(`${SITE}/kubernetes/res-pc-c-healthy`)
    await offer.getByRole("button", { name: "Apply platform update" }).click()
    await expect(dialog).toContainText("no machine is replaced")
    await page.evaluate(async (version) => {
      const { db } = await import(/* @vite-ignore */ "/src/mocks/db.ts" as string)
      db.kubernetesPlatformVersion = version
    }, pin)
    await dialog.getByRole("button", { name: "Apply update" }).click()
    await expect(page.getByText(/The platform update offer changed/)).toBeVisible()
    await expect(dialog).toHaveCount(0)
    if (pin) {
      await expect(offer).toContainText(`0.1.13 → ${pin}`)
      await offer.getByRole("button", { name: "Apply platform update" }).click()
      await expect(dialog).toContainText("worker nodes are replaced")
      await dialog.getByRole("button", { name: "Apply update" }).click()
      await expect(page.getByText("Platform update started")).toBeVisible()
    }
    await expect(offer).toHaveCount(0)
  }
})

// A container registry that was switched on after the cluster was made: the cluster is on the platform's version, but
// this update replaces its workers, so neither the offer nor the dialog may promise that no machine is replaced.
test("a cluster made before the registry is offered an update that says every worker is replaced", async ({ page }) => {
  await page.addInitScript(() => {
    const flags = globalThis as { __mockLBControllerUpdate?: boolean; __mockRegistryIdentityUpdate?: boolean }
    flags.__mockLBControllerUpdate = true // both at once: the replacement decides what is said
    flags.__mockRegistryIdentityUpdate = true
  })
  await page.goto(`${SITE}/kubernetes/res-pc-c-healthy`)
  const offer = page.getByTestId("k8s-platform-update")
  await expect(offer).toContainText("every worker node is replaced once")
  await expect(offer).not.toContainText("load balancer controller only")
  await offer.getByRole("button", { name: "Apply platform update" }).click()
  const dialog = page.getByRole("dialog")
  await expect(dialog).toContainText("Every worker node is replaced once, one at a time within each node group on each host")
  await expect(dialog).toContainText("several nodes can be replaced at the same time")
  await expect(dialog).toContainText("what is on the own disk of a replaced node is lost")
  await expect(dialog).not.toContainText("load balancer controller only")
  await dialog.getByRole("button", { name: "Apply update" }).click()
  await expect(page.getByText("Platform update started")).toBeVisible()
  // The mock keeps the offer unless the request named the registry: its own row says what was sent.
  const left = await page.evaluate(async () => {
    const { db } = await import(/* @vite-ignore */ "/src/mocks/db.ts" as string)
    return db.cloud.find((r: { id: string }) => r.id === "res-pc-c-healthy").data.cluster.registry_identity_update
  })
  expect(left).toBeUndefined()
  await expect(offer).toHaveCount(0)
})

test("the registry update of a cluster with GPUs says that their old node goes first", async ({ page }) => {
  await page.addInitScript(() => {
    ;(globalThis as { __mockRegistryIdentityUpdate?: boolean }).__mockRegistryIdentityUpdate = true
  })
  await page.goto(`${SITE}/kubernetes/res-pc-c-train`)
  await page.getByTestId("k8s-platform-update").getByRole("button", { name: "Apply platform update" }).click()
  const dialog = page.getByRole("dialog")
  await expect(dialog).toContainText("Every worker node is replaced once, those without GPUs one at a time within each node group on each host")
  await expect(dialog.getByTestId("k8s-gpu-nodes-replaced")).toContainText("the old node goes first")
})
