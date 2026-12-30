## 2026-12-30: Guarded runner usage totals

**What changed**
- The runner slot transaction stages job evidence and its deterministically keyed `RUNNER_JOB` history record before acknowledgement. The first archive pins the UTC month and payer. A timed completion can correct a zero once; its separate evidence-recorded timestamp prevents an older pass from seeing future evidence. Replay, lost jobs and missing clocks add nothing.
- The native minute charge reads only qualified archives under an explicit two-attribute overwrite-total rule. The previous-month path uses the profile lock and only corrects an open invoice. Job totals are not elapsed cloud-resource intervals or quota inputs.

**Still gated:** No production adapter attests the necessary GitHub timestamps. No default runner rate is seeded. Standby remains quota-only pending reliable placement-state intervals and a matching server rate. Handled by product code, checked only against synthetic unit cases.
