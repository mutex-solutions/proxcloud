# Branding the Login Pages

The login and registration screens your clients see are served by the bundled Keycloak instance, not by the portal itself. Branding them therefore means installing a custom Keycloak theme. You bake the theme into a small Docker image and copy it into the Keycloak pod at startup, using an init container declared in the Helm values.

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

This is a **Keycloak-owned screen**, not a ProxCloud console page. Its layout varies with the Keycloak version and installed theme; the ProxCloud-only mock capture suite does not provide a screenshot for it. Use the textual steps above and verify the result in your own configured identity provider.

