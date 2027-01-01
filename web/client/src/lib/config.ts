// Runtime config, injected by the nginx entrypoint as /config.js
// (window.__PROXCLOUD__). Dev falls back to the local docker-compose stack
// (API :8080, Keycloak :8090 realm `proxcloud`).
export type ProxCloudConfig = {
  apiUrl: string
  authIssuer: string
  authClientId: string
  authScope: string
  // Plain HTTP on a non-localhost origin is not a secure context: no WebCrypto, so no PKCE.
  // false (the default) refuses to sign in there; true signs in without PKCE (PROXCLOUD_ALLOW_INSECURE_AUTH).
  allowInsecureAuth: boolean
}

declare global {
  interface Window {
    __PROXCLOUD__?: Partial<ProxCloudConfig>
  }
}

const defaults: ProxCloudConfig = {
  apiUrl: "http://localhost:8080/api/v1",
  authIssuer: "http://localhost:8090/realms/proxcloud",
  authClientId: "proxcloud-ui",
  authScope: "openid profile email",
  allowInsecureAuth: false,
}

export const config: ProxCloudConfig = { ...defaults, ...(window.__PROXCLOUD__ ?? {}) }
// Every request appends "/path": an address set with a slash at its end would ask for "//path", which the API does not know.
config.apiUrl = config.apiUrl.replace(/\/+$/, "")
