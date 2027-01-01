### Fixed

- A request that waited for an instance of a function, during a cold start or a restart, no longer reaches it when the
  function stopped being public, was suspended or deleted, got a new caller token or lost the custom domain meanwhile.
  The function proxy now checks again right before it sends the request; before, a change made shortly before the
  instance was ready, or any change but the public mark and the custom domain, was missed.
