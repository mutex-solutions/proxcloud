## 2026-12-31: Share the ISO installer network projection

Server create readback, action refresh, and full inventory now use the same observed VM configuration to show manual installer settings. The shared projection matches guest reports to reservations by address and adapter MAC. The inventory decoder accepts omitted optional QEMU fields but still rejects malformed replies. Sampled inventory retains the installer settings only for the same VM identity.
