## 2026-12-25: guards for customers' content below the site's domain

**What changed**
- Container "services gateway": with `spec.objectStore.pagesWithoutCookies` (chart value `s3.pagesWithoutCookies`, from chart
  0.4.0) its tenant backend answers with `Content-Security-Policy: sandbox ...`, but for a plain `application/pdf` and a 304
  without a type. The admin ports do not. `StorePagesProblems` refuses the setting on a BOM with an older chart or none. A run
  records the setting with the gateway's own wave (`status.objectStore.pagesWithoutCookies`, and `pagesChanging` until then).
- Both consoles: `AccountCheck` stands before everything that calls the API. It asks when the account is not the one that
  signed in last in this browser; `proxcloud.lastAccount` in local storage holds that account's id and name.
- A rule with tests: no Go code reads or sets a cookie (`internal/server/cookies_test.go`), and the consoles set two display
  cookies for their own host and keep the session in the tab (`web/*/e2e-smoke/signin-account.spec.ts`).

**Why**
- S3, functions and sandboxes can lie below the site's own domain, which a browser takes for one site with the consoles and
  the sign-in service. A customer's page can plant a cookie for the whole domain and is sent every cookie set for it.
- The header does not go by the type of a file: the uploader and a signed link choose the type, and browsers read some
  unknown types as HTML.
- The switch is off for stores that run, because a website served from a bucket loses its cookies and local storage.

**Diagrams updated:** c2-containers.md (row "Helm chart `proxcloud-services-gateway`")
