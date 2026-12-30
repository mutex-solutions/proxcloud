## 2026-12-30: generation-bound GPU creation holds

The project handler binds selected `pveQuotaReservation` rows to VM build/job identities or a new Kamaji cluster generation. Project-wide GPU admission uses the renewed lock's work context for cross-location checks and writes. Exact VM readback or cluster row publication transfers the hold to inventory; ambiguous dispatch keeps it. No hardware or quota provider was added.
