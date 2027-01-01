## 2026-12-31: Reverse DNS lookups and zone creation

The DNS names component follows IPv4 reverse aliases and distinguishes a confirmed empty PTR set from an incomplete lookup. The PowerDNS client can check the SOA serial and PTR sets directly on every name server and seed a new zone in one request. It reads an existing zone only for its account and never reseeds it. API failures carry the operation, provider ID and HTTP status, not the server's error text.
