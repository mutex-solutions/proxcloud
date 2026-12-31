### Fixed

- A hold on a project's quota that had run out (left by a server create whose process stopped) was often never removed
  and counted against the quota for good. The same cause could make any database write conditional on a stored time
  miss its own record.
