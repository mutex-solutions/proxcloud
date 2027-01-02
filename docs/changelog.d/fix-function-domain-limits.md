### Fixed

- A public function now gets its full rate limit. The public function address sends all traffic to one proxy replica at a time, but each of the two replicas allowed only half of the limit, so callers got `429` at half of what the console showed. This is part of sandbox chart 0.3.4.
- The details of a function with a custom domain show what its certificate waits for: the `_acme-challenge` CNAME to add where the site offers one, or the DNS token to connect. This also works on a site that hides **Certificates**. Before, such a domain could stay at **Issuing certificate** with no record to add.
- A custom domain whose traffic CNAME is not right is removed after seven days, and the console, the guides and the API (`removalAt`) now say so and when. A new domain with the right CNAME is no longer removed while it waits for something else, such as a free slot at a full location, and no domain is removed on a DNS check without a usable answer. Each removal of this kind is stored together with its audit event (`EXPIRE`).
- The refusal of a certificate past the limit of 50 in a project says that the certificates of custom domains count too. They are not in the list of certificates.
