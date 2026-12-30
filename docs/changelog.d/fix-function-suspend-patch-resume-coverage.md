### Changed

- Regression coverage for function suspend, scale-settings `PATCH` and zero-floor resume answers now exercises the API routes while the cluster still counts the old instance (refs #721, #684): both a lagging ready status after a successful stop and a stop the cluster refused to take, followed by a `PATCH`, a resume and the deploy sync's repair.
