### Fixed

- **Open dependency alerts.** Both consoles' lockfiles move to minimatch 11.0.25 (GHSA-49wm-jrhm-7jr8,
  GHSA-2mvf-44v5-7m6v, GHSA-p9q2-3w37-w9wr). Only a build tool loads it there.
- **The `mcp-gateway` template's npm servers** move to minimatch 11.0.26, glob 15.0.14 and
  `@isaacs/nonrecursive-glob-match` 1.1.13 (the three above and GHSA-69rp-mmxg-f33g, GHSA-x3pc-7mcg-p4r2,
  GHSA-w4g8-mp59-hhc3, GHSA-ph72-6qx5-m2gq). The filesystem server matches its search patterns with minimatch.
  The published template image holds the old versions until it is built again and its pin moves.
- **The policy tests' Go module** moves the OTLP trace exporters to 1.48.0 (GHSA-49pp-h3pg-v763,
  GHSA-fjhj-hvgg-j937, GHSA-g3pw-h497-xqr9). Only tests build this module; nothing shipped holds it.
