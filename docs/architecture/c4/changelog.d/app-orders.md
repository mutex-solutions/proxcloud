## 2026-12-31: Project app orders

The project API checks an enabled app against its location, networks, quota, firewall, certificates and DNS.
It stores the public app row, sealed instance, immutable bundle, ordinary server builds and app job together
in PostgreSQL. Only a separate, audited request can return generated logins or the installation log.
