## 2026-12-31: GitHub Actions workload identity

The project token exchange verifies GitHub Actions identity tokens locally using public signing keys from the fixed GitHub issuer. Each API replica shares one bounded key cache across GitHub rules and makes no request at startup. The mint transaction binds each rule to the repository ID of its first successful exchange and checks that binding on later exchanges.
