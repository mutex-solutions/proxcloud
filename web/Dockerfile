# Multi-app FE image builder: --build-arg APP=client|admin
FROM node:24.22.2-alpine AS build
ARG APP
WORKDIR /app
COPY ${APP}/package.json ${APP}/package-lock.json ./
RUN npm ci
COPY ${APP}/ ./
RUN npm run build

FROM nginx:1.30.7-alpine AS runtime
# docker.yml never takes this stage from its build cache (no-cache-filters: runtime): its OS packages are fresh.
# Take every distro-patched Alpine package, as the api and sandbox-runtime images
# do: the nginx base tag lags Alpine's fixes (libxslt CVE-2026-87636/CVE-2026-9947,
# libxml2 CVE-2026-86144, libssl3/libcrypto3 CVE-2026-124709, busybox,
# busybox-binsh and ssl_client CVE-2026-140044), and naming packages one by one
# missed the next one.
RUN apk upgrade --no-cache
# The entrypoint writes a different Content-Security-Policy and Permissions-Policy for each console.
ARG APP
ENV PROXCLOUD_APP=${APP}
COPY nginx.conf /etc/nginx/conf.d/default.conf
COPY --from=build /app/dist /usr/share/nginx/html
COPY docker-entrypoint.sh /docker-entrypoint-proxcloud.sh
# Vite preserves copied public/ file modes, including a checkout's restrictive umask.
# Normalize only nginx's public assets, not application sources or secrets.
RUN chmod 0755 /docker-entrypoint-proxcloud.sh \
    && find /usr/share/nginx/html -type d -exec chmod 0755 {} + \
    && find /usr/share/nginx/html -type f -exec chmod 0644 {} +
EXPOSE 80
ENTRYPOINT ["/docker-entrypoint-proxcloud.sh"]
