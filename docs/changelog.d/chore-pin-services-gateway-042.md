### Upgrade notes

- **Object storage** (#1457). Upgrade the platform to get the second try on an unanswered S3 read
  (`proxcloud-services-gateway` 0.4.2). From 0.18.0 or its candidate the stores keep running. From 0.17.1 they
  restart first, once each. The gateway replaces its two pods one at a time. New requests can fail for a few
  seconds. The old pod gets 295 seconds to finish what it holds, or 30 on a platform before 0.17. Repeat a
  transfer that was cut. No machine is replaced.
