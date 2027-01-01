## 2026-12-31: Customer Prometheus scrapes one project

The customer API can serve a project's stored resource states to the customer's Prometheus. It checks project access and reads a bounded set of rows on the primary, without contacting providers. The optional `metrics` token level uses existing project tokens and grants only the scrape route. See C1 and C2.
