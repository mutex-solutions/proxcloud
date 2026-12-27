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

<a id="desec"></a>

## deSEC (`desec`)

Without write policies, the token can change DNS records across the account. Ordinary tokens can still read all domains in the account.

Tested against a fake API only. Tell us how it went.

- Certificates only. The portal adds and removes TXT values at challenge names.
- The portal lists all domains the credential can see.
- Avoid editing the same TXT set during a check or renewal. A change made at the same time can be lost.
- **API token** (`token`, line, required, secret, up to 128 bytes, pattern `^[!-~]+$`): Use a default deny policy and allow TXT writes at each exact challenge name.

In deSEC, create a dedicated API token with domain creation, domain deletion,
and token management turned off. Leave automatic policy creation off. Use the
shield icon next to the token to manage its [write policies](https://desec.readthedocs.io/en/latest/auth/tokens.html#token-scoping-policies).

1. Add the default deny policy first:

   ```json
   {"domain": null, "subname": null, "type": null, "perm_write": false}
   ```

2. Allow TXT writes at the exact challenge name. For a certificate for
   `example.org` or `*.example.org`, use:

   ```json
   {"domain": "example.org", "subname": "_acme-challenge", "type": "TXT", "perm_write": true}
   ```

   Replace the domain with your deSEC zone. For `shop.example.org` in this zone,
   use `_acme-challenge.shop`. Add an exact rule for every other challenge name
   the project needs. A wildcard in the subname does not expand.
3. Add the token in the certificate form to check the certificate name. If the
   token is already saved, use the [check API](api.md#dns-tokens-of-a-project)
   with the certificate name. **Prove writing** on the saved-token page checks
   only the zone apex. Listing a domain does not prove write access.

New TXT sets use the domain's minimum TTL. Existing sets keep their TTL.
