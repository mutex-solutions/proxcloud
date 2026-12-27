# DNS providers

<!-- Generated from the DNS provider table. Run go test ./internal/cloud/dnsnames -run TestDNSProviderGuide -update -->

If the portal offers a CNAME, add that record once. You do not need to give the portal a key.
Otherwise, use the smallest permissions your DNS provider offers. Enter credentials in the portal or through the [API](api.md#dns-tokens-of-a-project), never in chat.

Saving a credential only checks which domains it sees. To prove writing for a name, run a check with that name.
The portal adds a random TXT value at the challenge name and removes it. That proves writing there, not across the domain.

<a id="cloudflare"></a>

## Cloudflare (`cloudflare`)

The token can change all DNS records in zones where it has DNS Edit permission.

Tested against a fake API only. Tell us how it went.

- Certificates and connected zones. Connecting a zone lets you edit its records in the portal.
- The portal lists all domains the credential can see.
- Each TXT value is a separate record. Other values stay in place.
- **API token** (`token`, line, required, secret, up to 128 bytes, pattern `^[A-Za-z0-9_-]{40,128}$`): A token needs two rights at Cloudflare, for the domain it is for: Zone, DNS, Edit and Zone, Zone, Read. Make it for one domain alone. The Global API Key is not taken: it opens the whole account.

<a id="digitalocean"></a>

## DigitalOcean (`digitalocean`)

The token can change all DNS records for every domain on your DigitalOcean team. Use the CNAME instead if offered.

Tested against a fake API only. Tell us how it went.

- Certificates only. The portal adds and removes TXT values at challenge names.
- The portal lists all domains the credential can see.
- Each TXT value is a separate record. Other values stay in place.
- **Personal access token** (`token`, line, required, secret, up to 128 bytes, pattern `^dop_v1_[A-Za-z0-9_-]+$`): Choose the custom scopes domain:read and domain:update to list domains and add or remove DNS records. Do not edit _acme-challenge records by hand during a check, certificate order or renewal.
