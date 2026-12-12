### Changed

- **CI: the customer console's smoke test waits for a sign-in to finish before it looks at the page** (#920, refs #888,
  `web/client/e2e-smoke/signin-return.spec.ts`; no product code). Since #900 a failed sign-in callback leaves the
  address at `/` at once, so the test "a failed callback does not become the page to come back to" no longer waited for
  the sign-in it had just started: its address and its absent button already held while the browser was on its way to
  the provider and back, and its reload then met that navigation (`page.reload: net::ERR_ABORTED`). The job `spa-smoke
  (client)` failed on two of the four pushes to `main` that ran it after #900, and 4 times in 80 local runs. Both tests
  of the file now wait for the console's user init of the new session; 300 local runs in a row pass. The other test, "a
  sign-in from an invitation link comes back to the link", starts at the address it expects, so without the wait it
  passed 8 times in 10 with the return to the link broken; with it, it fails every time then.
