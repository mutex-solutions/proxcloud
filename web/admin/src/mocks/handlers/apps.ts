import { on } from "../router"

const app = {
  name: "web-server", title: "Web server with HTTPS", version: "1.0.0", stability: "preview",
  summary: "Serve a static site with nginx on Debian 13 and redirect HTTP to HTTPS.",
  licences: [{ name: "nginx", licence: "BSD-2-Clause", url: "https://nginx.org/" }],
  downloads: ["deb.debian.org", "security.debian.org"], needs: [],
  roles: [{ name: "server", image: "debian-13", size: { vcpu: 1, memoryMiB: 1024, diskGiB: 10 }, public: true, certificate: true }],
  enabled: false,
  providers: [
    { serviceId: "svc-proxmox-01", name: "Primary Proxmox", missingImages: [], unreachable: false },
    { serviceId: "svc-proxmox-02", name: "Secondary Proxmox", missingImages: ["debian-13"], unreachable: false },
  ],
}

on("GET /admin/apps", () => ({ data: [{ ...app }] }))
on("PUT /admin/apps/:name", ({ params, opts }) => {
  if (params.name !== app.name) return { errors: { code: 404, message: "App not found" } }
  const { enabled } = (opts.body ?? {}) as { enabled?: boolean }
  if (typeof enabled !== "boolean") return { errors: { code: 400, message: "enabled is required" } }
  app.enabled = enabled
  return { data: { enabled } }
})
