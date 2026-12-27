### Security

- **The mcp-gateway template's npm servers load axios 1.22.0 and hono 4.13.26.** These versions fix two open
  advisories: GHSA-26pv-57r2-4g6r (axios >=1.0.0 <1.22.0) and GHSA-fchq-xxfc-3c5m (hono <4.13.26), through
  `overrides` in package.json with the lock regenerated. The Dockerfile's version check fails the build when a copy
  differs. The template images a site runs do not change with this; a site runs the images it has until its
  templates move.
