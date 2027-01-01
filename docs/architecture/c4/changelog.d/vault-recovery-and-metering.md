## 2026-12-31: Bound Vault recovery, expiry and sampling work

Recovery derives its folder budget from the secret path limit and maximum depth, independently of metering. Exhausting the directory budget does not establish an inventory mismatch. Snapshot expiry can remove versions at the exact reserved key of a timed-out capture without a recorded version. Usage sampling runs up to four installations at once under the shared pass deadline. Each installation is sampled sequentially and yields its slot after a site-check or inventory timeout.
