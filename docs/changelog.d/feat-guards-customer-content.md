### Upgrade notes

- **Object stores that run answer as before.** The new switch for pages from buckets is off for them, no pod restarts because
  of it, and it can be used once the platform itself is upgraded to 0.18.0, whose gateway chart is 0.4.0.
- **The consoles ask nothing at the first sign-in after the update.** From then on each browser remembers the id and the name of
  the account that signed in last. On a computer that several people share, the next one sees that name in the question.

### Added

- **Pages from buckets can run without cookies** (`spec.objectStore.pagesWithoutCookies`, **Managed services → Settings → Managed
  S3**; on in the form for new stores). All buckets share one host below the site's domain, so a web page in a customer's bucket
  could plant a cookie for the whole domain and sign a visitor in to somebody else's account. The gateway (chart 0.4.0) now
  answers with `Content-Security-Policy: sandbox ...`, whatever type a file claims. Two answers go without it: one whose only
  type is exactly `application/pdf`, and a `304` without a type. Clients, uploads, downloads and signed links do not change. A
  website served from a bucket loses cookies and local storage ([details](docs/managed-object-storage.md#pages-from-buckets)).
- **Both consoles ask when another account than last time signs in**, before anything of the console runs: "You are now signed in
  as ..., last time it was ...", with **Continue** and **Sign out**. This makes a sign-in visible that somebody else's page
  planted. It does not remove the planted cookie: the question says where the cookies to delete lie.
- Tests that fail when Go code reads or sets a cookie, or when a console sets another cookie than its two display settings or
  keeps the session outside the tab.
