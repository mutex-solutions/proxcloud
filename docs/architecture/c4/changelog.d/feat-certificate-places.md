## 2026-12-25: one loop brings certificates to where they are used, until they were seen there

**What changed**
- New component "Certificate places", `internal/platform/project/cloud_cert_places.go`, and collection `certificatePlace`: one
  row per use of a certificate outside the project's load balancers, with the version the place was last seen to run.
- New maintenance job `certificatePlaces` (`DeliverCertificates`, every minute, registered in `maintenanceJobs` in
  `cmd/api/main.go`): asks every place again whose version is not the certificate's of now. Load balancers are in it, by the
  generations in their own row; they get no second record.
- A writer per kind of place (`SetCertificateWriter`) and four calls for other parts of the portal: `CertificateCheck`,
  `CertificateEnsure`, `CertificateMaterial`, `CertificateRelease`. No kind but the load balancer has a writer yet.
- The project's teardown clears the places before the project is `DELETED`, and is tried again when it cannot.
- `acme.Engine.Look` says what an order would wait for. The API now links `internal/acme`; it still orders nothing.

**Why**
- The tries after a new content lived in the process that stored it. A stop of the portal ended them, and on a site without
  the scheduled services sync, which is every new one, nothing looked again.
- "Delivered" has to mean "seen there". A loop that compares versions needs no memory of what was sent, so a lost call, a
  busy app and a server that is off are one case.
- A removal must win over a write that was queued before it. Both take the place's lock, the write reads the row after it has
  the lock, and the mark is stored before anything is taken away.
- The loop decides before it has a balancer's lock and may wait for it, so it asks again under the lock (`lbApplyWhen`), and
  the job waits for the applies it began: a stop of the portal ends them with it.
- What was seen at a place is worth nothing once its owner had another certificate, even after a change back. `revision`
  counts those changes, and a writer records what it saw only at the one it began with.
- Versions are compared for being the same, never for which is higher. After a restore of an older database the count starts
  again below what a place runs, so a place with the higher number would get nothing until the count had passed it.
- A certificate from before generations had one content, so its balancer is left alone: an update alone causes no push.

**Diagrams updated:** c3-components.md (component table), c4-code.md
