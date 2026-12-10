### Added

- **Both consoles serve the licenses of the npm packages they bundle at `/third-party-licenses.txt`** (#835,
  `web/admin/vite.config.ts`, `web/client/vite.config.ts`). The build writes the file with each bundled package's name,
  version, SPDX identifier and license text, and the image serves it next to the bundle. Until now the bundles carried
  no third-party notices apart from the Tailwind CSS banner, while MIT, ISC and BSD-3-Clause ask for the notice to go
  with redistributed code. The admin console's file holds 156 packages, the client console's 165.

### Changed

- **tailwind-merge 3.7.3 in both consoles and recharts 3.11.3 in the admin console** (#835, `web/admin/package.json`,
  `web/client/package.json` and their lock files). tailwind-merge 3.7.3 brings back the rule of 3.7.0 that a text size
  drops an earlier `leading-*` class (3.7.1 had removed it), and `truncate` now drops an earlier `overflow-*` or
  `whitespace-*` class. Four `cn()` results change, three badges and one table cell; their computed line height,
  overflow and white space are the same and the rendered pixels are identical. recharts 3.11.3 moves its d3 code to
  victory-vendor 38.1.1, which declares `MIT AND ISC AND BSD-3-Clause`; the new license file carries its text.
