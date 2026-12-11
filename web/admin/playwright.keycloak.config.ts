import { defineConfig } from "@playwright/test"

// The console's sign-in on a real Keycloak (Docker): the customer console's rig, ../client/e2e-keycloak/compose.yaml,
// realm "clients", client "proxcloud-admin". `npm run test:keycloak` starts it, runs these tests and stops it.
// The console is served by Vite on 5284.
export default defineConfig({
  testDir: "./e2e-keycloak",
  timeout: 60_000,
  reporter: [["list"], ["html", { open: "never", outputFolder: "playwright-report/keycloak" }]],
  use: { baseURL: "http://localhost:5284" },
  webServer: {
    command: "npx vite --port 5284 --strictPort",
    port: 5284,
    reuseExistingServer: false,
    timeout: 30_000,
  },
})
