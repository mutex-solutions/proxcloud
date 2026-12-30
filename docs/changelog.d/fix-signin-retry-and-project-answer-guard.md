### Fixed

- The customer console's **Try again** after `sso_unavailable` retries the refused request and the sign-in user initialization in place, without reloading the page. The sign-in discovery documentation now states the 10-second per-realm limit and its serial order. Refs #721.
- A source guard keeps customer project answers on the owner-normalizing `answerProject` path. Refs #721.
