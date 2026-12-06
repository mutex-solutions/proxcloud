#!/bin/sh
# smoke.sh: fail unless the npm on PATH bundles tar 8.0.2 or later, the first tar with the fix of every advisory
# of #611; then pack, install, ci and npx with that npm, offline; then a download with a wrong integrity.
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
# A download that fails its integrity check while tar still extracts it ends in npm's own EINTEGRITY error and a
# rollback, as with tar 7. The package is big and comes from a loopback server, so that the check fails before the
# extraction ends, as with a registry download. No network is used.
mkdir "$work/big" "$work/bad"
cd "$work/big"
printf '{"name":"npm-smoke-big","version":"1.0.0"}\n' > package.json
node -e 'for (let i = 0; i < 300; i++) {
    let s = ""
    for (let j = 0; j < 200; j++) s += `exports.v${j} = ${(i * 7919 + j * 104729) % 1000003}\n`
    require("fs").writeFileSync(`f${i}.js`, s)
  }'
npm pack --silent >/dev/null
node -e 'const data = require("fs").readFileSync(process.argv[1])
  require("http").createServer((req, res) => res.end(data)).listen(0, "127.0.0.1", function () {
    console.log(this.address().port)
  })' "$work/big/npm-smoke-big-1.0.0.tgz" > "$work/port" &
server=$!
trap 'kill "$server" 2>/dev/null || :' EXIT
i=0
until [ -s "$work/port" ]; do
  i=$((i + 1))
  if [ "$i" -gt 100 ]; then echo "the loopback server did not start" >&2; exit 1; fi
  sleep 0.1
done
cd "$work/bad"
printf '{"name":"bad","private":true}\n' > package.json
export npm_config_fetch_retries=0 npm_config_update_notifier=false
npm install --no-audit --no-fund "http://127.0.0.1:$(cat "$work/port")/npm-smoke-big-1.0.0.tgz"
node -e 'const fs = require("fs"), lock = JSON.parse(fs.readFileSync("package-lock.json"))
  lock.packages["node_modules/npm-smoke-big"].integrity = "sha512-" + Buffer.alloc(64, 7).toString("base64")
  fs.writeFileSync("package-lock.json", JSON.stringify(lock, null, 2))'
rm -rf node_modules
if npm ci --no-audit --no-fund --cache "$work/cache-bad" > "$work/bad.log" 2>&1; then
  echo "npm ci installed a tarball with a wrong integrity" >&2
  exit 1
fi
if ! grep -q '^npm error code EINTEGRITY' "$work/bad.log" || [ -e node_modules/npm-smoke-big ]; then
  cat "$work/bad.log" >&2
  echo "npm ci did not end a failed integrity check with EINTEGRITY and a rollback" >&2
  exit 1
fi
result="npm smoke: npm $(npm --version) with tar $(node -p 'require(process.argv[1]).version' "$NPM/node_modules/tar/package.json") OK"
cd /
rm -rf "$work"
echo "$result"
