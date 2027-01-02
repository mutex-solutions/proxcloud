## 2026-12-31: Operator decisions on direct mail

The operator API lists mail grants and held addresses, stores a decision for one gateway UUID and can free a held address. The operator console shows both on the page for app offers and reads the list again while a firewall write is pending. A decision commits together with its audit event; freed addresses go to the operator audit trail too.
