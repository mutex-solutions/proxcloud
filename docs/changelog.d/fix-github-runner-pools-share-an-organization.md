### Fixed

- GitHub runner pools of one organization waited for each other: every quiet pool delayed a job of another pool by up to a
  minute for each step of its VM, and with several of them the VM was thrown away before it was ready. The pools now work
  side by side.
- One runner VM used about 90 of the requests that GitHub allows an organization per hour, so all its pools could stop for
  up to an hour. It now uses about 30. A runner group that was opened to public repositories still gets no new runner.
- After GitHub's secondary rate limit, which can come without a waiting time, the portal asked again after five seconds. All
  pools of the organization now wait one minute.
- A function that builds from a repository which was taken out of the GitHub App only said "could not read branch head".
  Its builds now pause and it says to reconnect GitHub, and so does the list of branches.
