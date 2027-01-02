### Fixed

- Peering checks could keep unrelated network changes waiting until they timed out. The job now pauses between connections and retries an unreachable location on the next pass. The API log explains why isolation or firewall checks refused a new connection.
- Deleting a project no longer keeps servers, clusters and databases running while functions release custom domains. The project stays in deletion until DNS and certificate cleanup can finish.
- The rollback guides explain how to eject customer ISOs before returning to 0.19 and which coding records the required database restore loses. The network guide clarifies that paused Kubernetes workers do not answer on node ports.
