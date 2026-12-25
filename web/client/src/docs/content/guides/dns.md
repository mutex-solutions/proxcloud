# DNS zones

If your operator offers DNS, **DNS** in the sidebar lists your project's zones. Name servers answer for them once you delegate your domain.

## Create a zone

1. Open **DNS** and choose **Create zone**.
2. Enter the domain, such as `example.org`, then choose **Get ownership TXT record**. International names are converted to their canonical DNS form.
3. At your **current DNS host**, publish the exact TXT value at the full `_proxcloud-ownership.<domain>.` record name shown. Some DNS forms append the domain themselves; use only the relative name in that case. Use TTL 60 if available. Do not use a CNAME and **do not change your name servers yet**.
4. Choose **Verify TXT record**. The check uses operator-trusted DNS resolvers, not a server you supply. DNS caches (including cached missing records) can delay visibility; wait at least 10 seconds between attempts. A challenge expires after 30 minutes and reserves no domain. The value is shown only when the challenge is issued: if you lose it, cancel and start over.
5. Once **VERIFIED**, choose **Create verified zone** within 10 minutes. Proof works once for this exact project, DNS provider and domain. If create fails or times out, refresh the list before retrying: it may have succeeded upstream. If absent, cancel/start a new challenge; consumed proofs cannot be replayed.
6. Copy your existing DNS records, then delegate the domain at your registrar to the name servers shown in the zone list. After successful creation you may remove the ownership TXT record at the old host.

A zone name can be held by one project at a time, so an existing domain is refused. So is a name above or below a zone another project or your operator holds: `www.example.org` can't be added while someone else holds `example.org`, nor the other way round. A public suffix such as `co.uk` or `github.io`, unknown/internal suffixes and malformed labels are refused. Pending challenges never reserve names or exclude other projects, and ownership proof does not override an existing foreign zone.

A parent zone you already manage in the same project may hold the TXT record for a child zone; each child still needs its own record. A zone is not removed when its TXT record later disappears.

Wait 60 seconds between zone-creation attempts in this project, across all its DNS providers, also after a failed attempt; an answer that the service is busy does not count as an attempt. Creation is bounded to 10 seconds; a timeout can still mean the zone was created, so refresh the list first.

A project can have at most 50 zones. At the limit no new challenge starts and no zone is created; the zones you have keep working, also when there are more than 50. A zone whose creation ended without a clear answer counts too, until it shows in the list or the DNS server says that it does not exist. Delete one you no longer need, or use another project.

At most 10 live challenges and 20 new challenges an hour are allowed per project. Cancel unused challenges to free live capacity (the hourly budget still applies). **Close** only hides the dialog; the value stays in the page until you leave or reload it. **Cancel challenge / start over** invalidates that proof, not an existing zone.

## Records

Choose **Records** on a zone. Seeing them needs the permission to read the project's cloud resources, changing them the permission to manage these.

- **Name**: `www` for `www.example.org`, or `@` for the zone itself. The full name works too, with or without the final dot.
- **Type**: A, AAAA, CAA, CNAME, MX, NS, PTR, SRV or TXT.
- **Content**: one record per line. Saving replaces all records of that name and type. Text records are quoted for you.

When something else in the project needs a record in your zone, such as a certificate, the portal writes it, and your changes keep it:

- **TXT, CAA and SRV** records can have several values. Yours and the portal's stand side by side, and saving or deleting your values leaves the portal's. A value of your own that something in the project relies on stays when you remove it, and goes when nothing needs it any more.
- **A, AAAA, CNAME, MX and PTR** records have one owner. Changing one that the portal wrote or relies on is refused, with the name of what needs it: change it there.
- A record of yours that is in the way is never replaced unless you agreed to it.

Two changes of the same zone at the same time wait for each other. If you see "Another change of this zone is running", try again in a moment. A record that your operator switched off on the DNS server stays off when you save the list it is in. To switch it on, delete the record and add it again.

The zone's SOA record and its own NS records are managed by your operator. You can delegate a subdomain with NS records below the zone.

Deleting a zone deletes all its records. Deleting a project deletes its zones.
