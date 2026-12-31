### Fixed

- GitHub runner jobs can now reach public IPv4 addresses on every port except TCP 25 (mail). Only DNS, HTTP and HTTPS were open, so SSH, NTP and outside databases failed. Private, site and IPv6 addresses stay closed.
