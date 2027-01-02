## 2026-12-31: Separate saved peering settings from live availability

The operator API keeps the saved peering switch separate from provider status. Enabling peering requires a non-disabled provider, and the existing provider revision check rejects a concurrent status change. Switch-off and drain still work on disabled providers. After a write commits, a failed tunnel refresh leaves the saved response intact and omits tunnel data. Reads still report refresh failures so operators can verify a drain before rollback.
