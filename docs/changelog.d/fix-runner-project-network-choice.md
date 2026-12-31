### Fixed

- Resizing a GitHub runner pool in the console keeps its project network. Before, the pool moved to the isolated runner
  network without a word, and a pool that got a project network by an edit could not resume.
- The runner pool form offers only the project networks that the location has qualified for runners, and no network field
  when there are none. The project's runner connection (`GET /api/v1/project/{id}/github?purpose=runners`) lists the
  offered address modes per provider in `networkModes`.
