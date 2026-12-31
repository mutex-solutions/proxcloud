## 2026-12-31: Retire runner templates, open runner egress, name refusals

- A withdrawn runner template follows the ordinary delete: blocklist, tags, linked clones and users. The runner ledger is one of the users, because LVM-thin names no parent for a linked clone; a slot counts until it is GONE. The delete holds the provider's placement lock from that question to the destroy request, so a slot admitted before the withdraw is not missed. A missing ledger table refuses the delete.
- A runner VM's firewall drops IPv6, non-public and site ranges and TCP 25, then accepts all public IPv4. Jobs need SSH, NTP and outside services; mail is the port that gets the shared address listed.
- A refusal of site admission still matches one error, and now carries the failed check to the API log. The check names nodes and site settings, so no answer of the API shows it. It never holds the text of an upstream error, only a fixed name or an HTTP status.
