### Security

- **The sandbox template images that sites run now have npm with `tar` 8.1.3** (#757, #611; `deploy/templates/images.yaml`).
  The twelve `sandbox-*` pins move from `20261123-57e85c5` to `20261206-217e316`: the images that the
  `sandbox-templates` workflow built and pushed from `main` at `217e3165` (run 47687315703), which holds #732 and the
  same recipes as this release (`deploy/templates`, `cmd/mcp-gateway`, `go.mod` and `go.sum` are equal). These are the
  images that #732's entry says a later pull request pins. npm in `base`, `node`, `code-interpreter`,
  `code-interpreter-gpu` and the templates built on `base` (`codex`, `opencode`, `claude`, `amp`, `gemini`,
  `mcp-gateway`) bundles `tar` 8.1.3 in place of 7.5.22: CVE-2026-140229 and the twenty other `tar` advisories are
  gone from them. `browser` and `desktop` have no npm. `python` keeps its pin. #732's change of behaviour comes with
  them: `npm pack` of a folder that holds a hard link packs it.
  - **On a site that the installer set up**, `make upgrade` (stage 55) copies the new digests into the sandbox
    registry and pre-pulls them, and `sandboxTemplateAdopt` then moves the templates (`imageAdoption`, default `on`).
  - **On a platform that the portal installed**, the next apply renders the sandbox chart's `prepull` with the new
    `base` and `code-interpreter`. Template images are not BOM pins: the plan lists only the release (record only),
    and the sandbox chart stays 0.2.2. The sandbox provider that a run registers sets no `imageAdoption`, and
    `sandboxTemplateAdopt` moves only the templates of a provider with `imageAdoption` `on`, so the templates keep
    their images until an operator sets it or edits a template's image. `mcp-gateway` is not pre-pulled, so only an
    edit moves it.
  - Sandboxes that are already running keep their image.

  *Test.* The registry serves each of the twelve tags at the pinned digest. Trivy 0.76.2 (its database of
  2026-12-06, 13:05 UTC) on the twelve published digests, linux/amd64, all packages listed: npm's `tar` is 8.1.3 in
  the ten images that have npm, no `tar` in a `node_modules` folder is older than 8, and none has CVE-2026-140229. The
  plan from the BOM of `0.14.1` has the release row alone; the sandbox chart's `prepull` values name the two new
  digests.
