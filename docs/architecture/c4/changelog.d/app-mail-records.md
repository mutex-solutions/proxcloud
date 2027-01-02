## 2026-12-31: Conditional DNS records for apps

`internal/apps` checks every DNS record when it opens a bundle, then renders only the records selected by the form. This lets a mail app choose one SPF policy for direct delivery or a relay. The app ID in the DKIM selector keeps separate installations from publishing keys at the same name. Only `mail` can request mail policy records and MX. The manifest remains a test fixture, outside the embedded catalog.
