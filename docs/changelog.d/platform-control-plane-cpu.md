### Fixed

- New platforms default to 4 cores per control plane machine instead of 2, so the API server and controllers have more CPU. Existing platforms keep their size. **Check** now warns when a control plane machine averages more than 80% CPU in the last hour and explains how to give it more cores. The warning does not block an apply or upgrade.
