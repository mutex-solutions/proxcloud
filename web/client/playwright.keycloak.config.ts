import { defineConfig } from "@playwright/test"

// The ProxCloud login theme on a real Keycloak (Docker). `npm run test:keycloak-theme` starts
// e2e-keycloak/compose.yaml, runs these tests and stops it. Screenshots: playwright-report/keycloak-theme.
export default defineConfig({
  testDir: "./e2e-keycloak",
  timeout: 60_000,
  reporter: [["list"], ["html", { open: "never", outputFolder: "playwright-report/keycloak-theme" }]],
  use: { baseURL: "http://localhost:8091" },
})
