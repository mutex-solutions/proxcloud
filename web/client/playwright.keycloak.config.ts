import { defineConfig } from "@playwright/test"

// The ProxCloud login theme on a real Keycloak (Docker), and the console's sign-in against it. `npm run
// test:keycloak-theme` starts e2e-keycloak/compose.yaml, runs these tests and stops it. Screenshots:
// playwright-report/keycloak-theme. The console is served by Vite on 5283; baseURL is Keycloak, for theme.spec.ts.
export default defineConfig({
  testDir: "./e2e-keycloak",
  timeout: 60_000,
  reporter: [["list"], ["html", { open: "never", outputFolder: "playwright-report/keycloak-theme" }]],
  use: { baseURL: "http://localhost:8091" },
  webServer: {
    command: "npx vite --port 5283 --strictPort",
    port: 5283,
    reuseExistingServer: false,
    timeout: 30_000,
  },
})
