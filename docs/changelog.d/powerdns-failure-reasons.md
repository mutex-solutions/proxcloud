### Fixed

- **Test connection** of a PowerDNS provider, the log of the periodic sync and the log of a failed request say again why the
  server cannot be used: connection refused, no such host, no answer in time, a certificate that is not valid, the HTTP status,
  or an answer that is not from the PowerDNS API. They said only that the call failed. When the server refuses a record, the
  message names the record and its type. The server's own text still appears nowhere.
