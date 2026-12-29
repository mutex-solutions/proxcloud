### Added

- **API level 4** adds live network and security group IDs to server detail reads only. If the API cannot verify an attachment, it reports `"unavailable"` instead of an empty collection. Lists and actions omit both fields.
- Resource reads report load balancer flavor, bucket object lock and Kubernetes API source ranges. Security group rule changes return the firewall's updated rule list even if the cache could not save it.
