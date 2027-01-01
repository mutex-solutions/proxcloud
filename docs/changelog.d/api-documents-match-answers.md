### Fixed

- The customer OpenAPI document described the registry repository list one level too deep. It now matches the answer:
  `data` is the list of names and `paging` stands beside it.
- Error answers of the registry, Vault and S3 key routes, and the `401` of a deleted account, now name their JSON body
  in the OpenAPI document.
- The OpenAPI document now shows both answers of a sandbox template delete (an alias in the path answers the names that
  remain), how audit and function log queries treat wrong values, where `x-region-id` counts, and the cluster, database
  and bucket fields that the Terraform provider reads. Function update and rollback are documented as refusing unknown
  fields, sandbox keys and template aliases as ignoring them.
- A billing profile update is now described as one of three bodies: payment settings, invoice recipients, or complete
  billing details. A body that the API refuses, such as one with a first name only, no longer fits the document.
- The E2B document lists the `400`, `403`, `404`, `409`, `500` and `503` answers that were missing. Templates answer
  `lastSpawnedAt` (always null, the last use is not recorded), and times and builds have the documented form, also for
  templates from older versions. Sandbox logs of `/v2` have the documented fields.
- A built-in sandbox template without a size in the provider configuration is listed with what its sandboxes get, 1 vCPU
  and 1 GiB, and no longer with 0.
- The E2B document no longer promises that a create with the same `Idempotency-Key` is replayed: the key is ignored, and
  a repeated create can start, and bill, a second sandbox. It now says that pause, resume, fork and the connect to a
  paused sandbox answer `403` and change nothing, whatever `memory` says.
- Discarding a paused sandbox in the project API answers errors as `{"errors":{"code","message"}}` like every other
  route, no longer in the E2B form. Resuming one without a body is read as the default of 300 seconds and no longer
  refused with `400`.
- `PUT /organizations/{id}` answers the new `updatedAt`, no longer the one from before the change.
- The Helm chart refuses an SMTP host without a sender address (`api.mail.smtp.host` without `api.mail.from`), because the
  API then dropped every mail without an error. If you set only the host, set `api.mail.from` before you upgrade, or clear
  the host when mail is set up in the operator console. `PROXCLOUD_MAIL_SMTP_HOST` and `PROXCLOUD_MAIL_FROM` in
  `api.extraEnv`, also empty ones, win over these values. `api.mail.from` now also counts when only the host comes from
  `api.extraEnv`.
- The configuration reference now lists the switches of managed services, template updates and three mail queues, and the
  Compose guide lists `PLATFORM_SKIP_ROLLOUT_GATE`.
- Two changes of this release that no entry named: `POST /account/name` refuses a body that is not valid JSON with `400`,
  and deleting a paused sandbox answers `503` while its snapshot cleanup is unfinished (repeat the same request).
