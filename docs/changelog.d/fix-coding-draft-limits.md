### Fixed

- Coding tasks now save text edits even when Git attributes hide the diff. The form no longer sends a model typed for another agent after a switch to a location that offers only `dsh`, which takes no model.
- A timeout while preparing a new draft no longer blocks follow-ups or deletion. Retrying the same change and title can reuse the branch after GitHub refused the pull request. Drafts have five minutes to finish, with two requests per API replica and a 64 MiB limit on distinct file contents to upload.
