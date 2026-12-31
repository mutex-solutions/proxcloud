### Fixed

- One project's slow upstream registry could occupy all copy slots of the registry mirrors for up to an hour, and first
  pulls of other projects got 429 meanwhile. A copy now ends when its source sends nothing for a minute, or stays under
  128 KiB a second on average after a grace of three minutes. New copies from that host pause for ten minutes, for that
  project only. Layers that arrived in full are kept, and a layer that was cut starts again. See
  [Registry mirrors](../registry-mirrors.md).
- The proxy in front of sandboxes kept connections without a request open for as long as the client did. It now
  closes them after two minutes. Open WebSockets and streams are not affected.
- A provider's stored credential for Prometheus, PowerDNS or TrueNAS was sent to whatever address was saved later.
  Saving another server now needs the credential again, and the Prometheus connection test shows only the HTTP status of
  a refusal, not its text. See [the rules](../api.md#credentials-of-a-provider).
- Prometheus headers that carry a credential, such as `X-Api-Key` or `Cookie`, were stored in plain text, where
  read-only operators see them. They are now refused, on every route that takes the metrics settings. Settings that are
  stored already keep working: move such a credential to the password or token field, and replace it if read-only
  operators should not have it.
