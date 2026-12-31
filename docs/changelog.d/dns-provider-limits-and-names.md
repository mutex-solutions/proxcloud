### Fixed

- A certificate with many names in one deSEC domain is issued. deSEC takes 15 changes of a domain in a minute, and the portal
  gave up at the 16th. It now waits for as long as deSEC asks, up to three minutes for each value.
- A change that a DNS provider refused because of its rate limit no longer blocks the name for some minutes, as if it could
  still arrive.
- A domain with letters such as "ü" can be used with a Cloudflare token, for certificates and as a connected zone. Check a
  token that was saved before once more, so that the portal reads its domains again.
- A certificate that is changed to entirely different names is issued at the first try. Let's Encrypt refused that order, and
  the next try came an hour later.
