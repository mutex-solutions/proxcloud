import path from "node:path"
import { defineConfig } from "vite"
import react from "@vitejs/plugin-react"
import tailwindcss from "@tailwindcss/vite"

export default defineConfig({
  plugins: [react(), tailwindcss()],
  // The license text of every npm package the bundle contains, served next to it as
  // /third-party-licenses.txt: the notice MIT, ISC and BSD-3-Clause ask for when the code is redistributed.
  build: { license: { fileName: "third-party-licenses.txt" } },
  resolve: {
    alias: { "@": path.resolve(__dirname, "./src") },
  },
  server: { port: 5173 },
})
