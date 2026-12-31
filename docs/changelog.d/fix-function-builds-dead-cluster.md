### Fixed

- Functions built from GitHub: a location whose cluster stops answering no longer stops the builds of every other location. Its open build attempt is closed 35 minutes after its start and charged only through the last time it was seen running, so the deletion of its project goes on. A Remove of the site with the option for a cluster that does not answer no longer waits for its builds.
- `PROXCLOUD_GITHUB_BUILD_EXECUTOR=false` stops new builds only. Builds that already run are no longer cancelled.
- A build no longer uses up its three attempts during a short outage of GitHub or the registry: the second attempt follows after 5 minutes and the third after 20.
- A queued build shows why it does not start.
