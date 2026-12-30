## 2026-12-30: Managed Vault installation settings

**What changed:** The installation spec validates private one-voter placement and selects a Vault component only from an explicitly enabled, pinned BOM. Save, Check and Apply still refuse activation.

**Why:** An older client must not lose saved settings, and a spec edit or chart pin cannot replace evidence of custody and a verified backup.

**Diagrams updated:** none; updated the code view of the platform lifecycle.
