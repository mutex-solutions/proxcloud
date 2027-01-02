#!/bin/sh
# npm-tar8.sh: replace the tar 7.5.22 that the npm on PATH (11.21.2) bundles with tar 8.1.12 (#611).
#
# Why: npm still bundles tar 7.5.22, which lacks the fixes in tar 8, including CVE-2026-140229.
# tar 8.1.12 also includes the upstream stream-close guard needed for npm's integrity-error rollback.
# How: tar 8 dropped Node streams and callbacks, so npm breaks when only its tar folder is swapped. npm-tar8.diff
# ports npm's own tar callers (npm, pacote, node-gyp, libnpmdiff) to the tar 8 API, with the hunks of the open
# upstream tar 8 work:
#   npm, libnpmdiff  https://github.com/npm/cli/issues/10404 (the deps/tar-8 branch it links)
#   pacote           https://github.com/npm/pacote/pull/549 (lib/dir.js fitted to pacote 21.5.2)
#   node-gyp         https://github.com/nodejs/node-gyp/pull/3396
# One change is ours: pacote's #extract waits for tar to settle before it reports an error of the download, so that
# npm's rollback does not race with the last writes of tar (smoke.sh checks it).
# The patched files keep their licences: npm Artistic-2.0, pacote and libnpmdiff ISC, node-gyp MIT.
# Replace this shim when an npm release bundles tar >= 8.1.12; keep the smoke check.
# Any npm other than 11.21.2 with tar 7.5.22 stops the build here, so a bump of npm cannot skip this silently.
set -eu
HERE=$(cd "$(dirname "$0")" && pwd)
NPM=$(dirname "$(dirname "$(readlink -f "$(command -v npm)")")")
TAR_VERSION=8.1.12
TAR_SRI=sha512-4XjYPYgLAbjmPxcXv/3CNUO3aNJ17yVhYGbGLlI7ZUnT9BU8Jy24Vs1+6IhLzx3DGPdTom1SNkuvvXblX4CH2w==
version() { node -p 'require(process.argv[1]).version' "$1/package.json"; }
test "$(version "$NPM")" = 11.21.2
test "$(version "$NPM/node_modules/tar")" = 7.5.22
work=$(mktemp -d)
# A cache of its own, removed with $work: the image keeps no npm cache from this step.
(cd "$work" && npm_config_cache="$work/cache" npm pack --silent "tar@$TAR_VERSION" >/dev/null)
sri=$(node -e 'process.stdout.write("sha512-" + require("crypto").createHash("sha512")
  .update(require("fs").readFileSync(process.argv[1])).digest("base64"))' "$work/tar-$TAR_VERSION.tgz")
test "$sri" = "$TAR_SRI"
rm -rf "$NPM/node_modules/tar"
mkdir "$NPM/node_modules/tar"
tar -xzf "$work/tar-$TAR_VERSION.tgz" -C "$NPM/node_modules/tar" --strip-components=1 --no-same-owner
rm -rf "$work"
(cd "$NPM" && patch -p1 --forward --no-backup-if-mismatch < "$HERE/npm-tar8.diff")
for p in "$NPM" "$NPM/node_modules/pacote" "$NPM/node_modules/node-gyp" "$NPM/node_modules/libnpmdiff"; do
  node -e 'const fs = require("fs"), f = process.argv[1] + "/package.json", j = JSON.parse(fs.readFileSync(f))
    if (!j.dependencies.tar) process.exit(1)
    j.dependencies.tar = "^" + process.argv[2]
    fs.writeFileSync(f, JSON.stringify(j, null, 2) + "\n")' "$p" "$TAR_VERSION"
done
test "$(version "$NPM/node_modules/tar")" = "$TAR_VERSION"
echo "npm-tar8: npm 11.21.2 at $NPM now uses tar $TAR_VERSION"
