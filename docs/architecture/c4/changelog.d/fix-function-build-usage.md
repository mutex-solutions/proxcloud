## 2026-12-30: Function build usage evidence

**What changed:** The worker records the end of the observed interval separately from the last API read. The sandbox billing provider rates only the verified interval for that attempt, under one minute watermark across live and archived reads. Admission uses the database clock for the rolling project quota.

**Why:** An unresponsive cluster cannot prove further usage. Pending attempts must not be charged for scheduling delays, and starting another attempt must not reset the previous one’s bill.

**Diagrams updated:** none. See the function build usage row in `c3-components.md`.
