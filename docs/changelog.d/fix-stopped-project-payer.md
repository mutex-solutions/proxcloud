### Fixed

- **A project that was stopped and then moved to another billing profile is charged once, to the profile that had it until the
  stop.** A stopped project is one that is disabled, suspended or scheduled for deletion. These cases were wrong:
  - It moved to a profile that was not active yet and was activated in the same month. The time before the stop was charged to
    both profiles, and after an enable the time the project was down too.
  - It was stopped in one month, moved in a later month and was then deleted. The new profile was charged for the month of the stop.
  - It moved before the next charge ran. The last part before the stop, up to an hour, was charged to nobody.
  - Its organization moved to another profile while the deletion was starting. The final charge could go to the wrong profile.

  The portal now keeps the time of a move. The profile left is charged up to the stop during the move, and the profile joined
  pays for nothing before it. A charge for a month that is over never opens a bill for that month. Bills already issued are not
  changed.
- **Traffic of a project that moves to another billing profile is charged once.** Both profiles were charged for the traffic of
  the whole month. Now each pays for what was used while it had the project.
- **A project that moves in the first minutes of a month no longer puts the new month's traffic on the bill of the month
  before.**
- **The last hour of a month is charged when a project moves or is deleted just after midnight,** before the charge that closes
  the month. It was charged to nobody.
- Projects that an older version stopped or moved need no action. For a move before the upgrade the portal does not know the
  time: a profile activated since then pays from its activation, and traffic on the bill of the profile left is not charged to
  the profile joined again. For a stop before the upgrade nothing more is added to a month that is over. During a rolling
  upgrade the same holds for what a portal of the older version stops, moves or meters.
- **A rented server that a port fault has cut off is no longer charged up to a move of its project.** After an upgrade, a
  project that moved to another billing profile before the first charge was charged for such a server until the move. The charge
  now ends at the fault there too.
