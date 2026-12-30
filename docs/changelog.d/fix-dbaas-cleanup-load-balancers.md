### Fixed

- Database deletion keeps its cleanup marker while a PostgreSQL reader or Kafka broker LoadBalancer Service still exists, or the relevant Service inventory cannot be verified.
