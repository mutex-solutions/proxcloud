## 2026-12-25: certificates are proved through the names engine

**What changed**
- `dnsnames.Engine` got `Doors`, `Prove` and `Unprove` (`internal/cloud/dnsnames/door.go`): the ways of a certificate's proof to its name
  that need no stored token. They are a zone of the project, a name the site gave to a server or a load balancer of the project, and a CNAME
  record to the project's own label below the site zone.
- `project.CertificateDNS` asks for a door before it takes a DNS token of the project, and `certDoor` says the same to the form. Both moved
  to `internal/platform/project/cloud_cert_door.go`.
- The site writes proofs in its own zone, as the project `site` with the owner `cert/<id>`.
- A row of `dns_name` has `sentAt` and `sent`. One whose last write had no answer stays for five minutes although nobody wants it any more, and
  on a server that takes whole sets (`dnsnames.WholeSets`) nothing else is written at its name meanwhile.
- `acme.TXTWriter` got `Writer`: who writes a value is stored with the order (`txt.by`) before the write, and only that one takes it out.
- `Doors` looks into the public DNS for the name servers of a zone too: a zone that its domain does not ask is no way.
- Before an order the token of a zone at Cloudflare proves again that it may write (`certProveWriting`), unless it did minutes ago. A write that
  Cloudflare refuses is noted on the token's row by whoever sent it (`Credentials.mayNotWrite`).
- The save of a site zone looks under its lock whether proofs stand in the zone it gives up (`dnsnames.Proving`).
- `acme.Engine.Site` gets the site's endings, so the weekly share of a project for names of the platform counts.

**Why**
- A customer's domain is often at a DNS host the portal cannot write to. One CNAME record, made once, covers all of them, and no
  credential of the customer is stored.
- The label is a digest of the project's id and the name instead of a random one in a table. A restored database cannot give it to somebody
  else, and the record the customer made stays right.
- Which way is open is asked again before each order and each value. An authority may skip its own look at a name that was proved lately, so
  the portal's look alone keeps a certificate from a project that has the name no more.
- An automatic name is a grant only by the row of the site and by who has that server now. A row that a project itself has at such a name says
  only that it asked for it.
- A process that is killed right after it sent a write leaves a value that arrives after the next one looked. The row was gone by then, and
  nobody would have found the value. PowerDNS replaces whole sets, so there the late write also takes back an edit that was answered with yes.
- One token of the site writes the proofs of all projects that use a CNAME record. The next order has to know that it lost the
  right, whichever write found it out. Else each order asks the authority in vain, and the form says that nothing is to be done.
- Without `txt.by` a token had to guess from missing rows whether a value was its own, and deleted a customer's record with the same text.

**Diagrams updated:** c3-components.md (rows "DNS names" and "Certificate renewal"), c4-code.md
