# node — Node.js 24 LTS (the base template has Node 20) with npm, yarn, corepack, git.
FROM docker.io/library/node@sha256:6b9d4ea31e614e29f364bf75758458731eb1e105b80c99667438dd6b3fe262e0
USER root
# Keep the full upstream toolchain; apply fixes available in this Debian release.
RUN apt-get update && apt-get upgrade -y \
 && apt-get install -y --no-install-recommends sudo \
 && rm -rf /var/lib/apt/lists/*
# The image's npm 11.19.1 bundles vulnerable undici 6.28.0 and brace-expansion 5.0.9; use the
# same fixed npm as the base template (11.21.2 bundles undici 6.29.1 and brace-expansion 5.0.12).
RUN npm install -g npm@11.21.2 \
 && npm cache clean --force \
 && test "$(npm --version)" = 11.21.2
# npm 11.21.2 bundles tar 7.5.22 (CVE-2026-140229 and twenty more advisories, fixed only in tar 8), and no npm
# release bundles tar 8 yet: put tar 8.1.3 (pinned sha512) into npm and port npm's tar calls to it. Remove when
# an npm release bundles tar >= 8.0.2 (#611; common/npm-tar8/npm-tar8.sh). The kit stays in the image as a record.
COPY common/npm-tar8/ /opt/proxcloud-npm-tar8/
RUN /opt/proxcloud-npm-tar8/npm-tar8.sh && /opt/proxcloud-npm-tar8/smoke.sh
COPY common/setup-user.sh /usr/local/sbin/proxcloud-setup-user
RUN proxcloud-setup-user
WORKDIR /home/user
