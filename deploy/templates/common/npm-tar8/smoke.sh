#!/bin/sh
# smoke.sh: fail unless the npm on PATH bundles tar 8.0.2 or later, the first tar with the fix of every advisory
# of #611; then pack, install, ci and npx with that npm, offline.
set -eu
NPM=$(dirname "$(dirname "$(readlink -f "$(command -v npm)")")")
node -e 'const v = require(process.argv[1] + "/node_modules/tar/package.json").version
  const [major, minor, patch] = v.split(".").map(Number)
  if (major < 8 || (major === 8 && minor === 0 && patch < 2)) {
    console.error(`npm bundles tar ${v}; tar 8.0.2 or later is needed (#611)`)
    process.exit(1)
  }' "$NPM"
work=$(mktemp -d)
# A cache of its own, removed with $work: the image keeps no npm cache from this test.
export npm_config_cache="$work/cache"
mkdir "$work/pkg" "$work/app"
printf '{"name":"npm-smoke","version":"1.0.0","bin":"cli.js"}\n' > "$work/pkg/package.json"
printf '#!/usr/bin/env node\nconsole.log("NPM_SMOKE_OK")\n' > "$work/pkg/cli.js"
printf '{"name":"app","private":true}\n' > "$work/app/package.json"
cd "$work/pkg"
npm pack --silent >/dev/null
cd "$work/app"
npm install --offline --no-audit --no-fund ../pkg/npm-smoke-1.0.0.tgz
npm ci --offline --no-audit --no-fund
test "$(npx --offline npm-smoke)" = NPM_SMOKE_OK
result="npm smoke: npm $(npm --version) with tar $(node -p 'require(process.argv[1]).version' "$NPM/node_modules/tar/package.json") OK"
cd /
rm -rf "$work"
echo "$result"
