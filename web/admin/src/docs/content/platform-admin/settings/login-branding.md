# Branding the Login Pages

The login and registration screens your clients see are served by the bundled Keycloak instance, not by the portal itself. Branding them therefore means installing a custom Keycloak theme. With the Helm chart, you bake the theme into a small Docker image and copy it into the Keycloak pod at startup, using an init container declared in the Helm values. On the one-host install, you replace the theme files it mounts (see *On the one-host install* below).

The chart already ships one theme, `proxcloud`, in the console's look, mounted at `/opt/keycloak/themes/proxcloud`. Your own theme takes its place at that path, not a place beside it.

## Getting a theme

In rising order of effort:

- Take an open-source theme like Keywind and restyle it.
- Use a theme generator or marketplace (Keycloakify-based tooling, for instance).
- Write your own from scratch, following the Keycloak theming docs.

## Packaging the theme as an image

A multi-stage Dockerfile keeps the final image tiny — all it has to carry is the compiled theme files under `/theme`:

```dockerfile
# Stage 1: fetch the theme source
FROM alpine/git AS source
WORKDIR /src
RUN git clone https://github.com/your-org/your-keycloak-theme.git .

# Stage 2: build it
FROM node:18 AS builder
WORKDIR /build
COPY --from=source /src .
RUN npm install && npm run build

# Stage 3: final image = just the theme files
FROM alpine
COPY --from=builder /build/dist /theme
```

Push the image to a registry your cluster can pull from.

## Mounting the theme into the pod

In your ProxCloud Helm values, add an init container that copies the theme into a shared `emptyDir` volume, and mount that volume at Keycloak's theme directory:

```yaml
keycloakx:
  extraInitContainers: |
    - name: theme-provider
      image: registry.example.com/proxcloud-keycloak-theme:latest
      imagePullPolicy: Always
      command: ["sh", "-c", "cp -R /theme/* /keycloak-theme/"]
      volumeMounts:
        - name: custom-theme
          mountPath: /keycloak-theme
  extraVolumeMounts: |
    - name: custom-theme
      mountPath: /opt/keycloak/themes/proxcloud
  extraVolumes: |
    - name: custom-theme
      emptyDir: {}
```

These two values replace the chart's own `extraVolumes` and `extraVolumeMounts` (Helm replaces a whole value), which mount the `proxcloud` theme at the same path. Keep yours alone on that path: Kubernetes refuses a pod with two mounts on one path. Keep the directory name `proxcloud` too: the realm job selects the theme by that name.

Apply the change:

```bash
helm --namespace proxcloud upgrade proxcloud deploy/charts/proxcloud -f values.yaml
```

Since the volume is an `emptyDir`, the copy runs on every pod start — bump the image tag (or leave `imagePullPolicy: Always` in place) to roll out theme updates.

## Selecting the theme in the realm

With `keycloakConfigCli.enabled`, there is nothing to pick: its job selects `proxcloud` as the login theme of the realms it writes, when it applies a changed realm file. keycloak-config-cli skips a realm file it has already imported unchanged, so a theme picked under another name in **Realm settings > Themes** stays until an install or upgrade changes the realm file, and is then reset to `proxcloud`.

With `keycloakConfigCli` off, open your realm in the Keycloak admin console, go to **Realm settings > Themes**, and pick `proxcloud` as the login theme. Save.

Once the Keycloak pod restarts, load the client portal login page to confirm.

## On the one-host install

The one-host install (`./proxcloud-up.sh install`) needs no image and no init container. Its Keycloak service mounts the chart's theme directory of your checkout, `deploy/charts/proxcloud/files/keycloak-theme/proxcloud`, read-only at `/opt/keycloak/themes/proxcloud` (the `keycloak` service's `volumes` in `deploy/compose/compose.yaml`).

1. Put your theme's files in that directory, in place of the shipped ones, and keep the directory name `proxcloud`. The shipped theme is small: `login/theme.properties` (Keycloak's `keycloak.v2` pages with one more stylesheet), `login/resources/css/proxcloud.css` (the colours), `login/resources/img/logo.svg` (the logo) and `login/messages/messages_en.properties` (the title texts). To change only the logo or the colours, edit those files.
2. Restart Keycloak after every change: a stylesheet change may show at once, but the theme settings and texts change only after the restart. In `deploy/compose`, where `.env` names the project:

   ```bash
   docker compose restart keycloak
   ```

3. Reload the login page without the browser's cache (a hard reload, or a private window). The stylesheet and the logo keep the same address after a restart, and browsers may keep them for up to 30 days.

There is nothing to select: `./proxcloud-up.sh install` and `upgrade` run the one-shot `keycloak-config` service, which sets `proxcloud` as the login theme of realm `clients` (your clients) and realm `master` (your operators), so both sign-in screens change.

Your theme lives in the checkout, not in what `./proxcloud-up.sh backup` saves (the database, `.env` and, in TLS mode `internal`, the site CA), so keep a copy of it with your own files. Before you update the checkout to a new release (the *Upgrade* section of `deploy/compose/README.md`), the theme directory must hold the shipped files again: `git checkout` refuses to switch releases over a file you changed that the release changes too.

1. Copy your theme files somewhere outside the checkout.
2. At the top of the checkout, put the shipped theme back and remove the files you added there:

   ```bash
   git checkout -- deploy/charts/proxcloud/files/keycloak-theme/proxcloud
   git clean -fd -- deploy/charts/proxcloud/files/keycloak-theme/proxcloud
   ```

3. Update the checkout and run the upgrade as the README says.
4. Copy your theme files back into the directory and restart Keycloak (`docker compose restart keycloak` in `deploy/compose`).

## Checking the result

This is a **Keycloak-owned screen**, not a ProxCloud console page. Its layout varies with the Keycloak version and installed theme; the ProxCloud-only mock capture suite does not provide a screenshot for it. Use the textual steps above and verify the result in your own configured identity provider.

