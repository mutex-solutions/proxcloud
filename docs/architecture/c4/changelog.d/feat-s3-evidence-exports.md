## 2026-12-31: Independent S3 archive exporters

**What changed:** Native billing writes a revision with each project or organization funding move. `s3-meter capture-owners` records effective funding before the month and funding plus bucket history after it, independently of gateway usage. Offline exporters join these snapshots and a site's sequenced HTTP exchange and GET delivery journals into the existing draft inputs.

**Why:** A response counter does not measure delivered payload, and today's payer cannot prove who funded a request. The opening and closing revisions detect moves away and back. Coverage review and signing stay with the independent authorities; no observer or billing dependency enters the tenant request path.
