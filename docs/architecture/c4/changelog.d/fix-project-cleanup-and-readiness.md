## 2026-12-31: Retry sandbox discard and confirm scale-down and image cleanup

- Paused sandbox DELETE commits a discard marker before snapshot cleanup. The pause lock serializes retries, resume cannot claim a discarding record, and the record is removed only after the snapshot charge is archived. Snapshot billing publication checks the template deletion fence under the template row lock.
- Function sync confirms readiness on a fresh Deployment status read before ending an unready interval or trimming unplaced replicas. An inconclusive read defers scale-down.
- Ordinary registry cleanup and function build cleanup use the same complete tag-list check. A listing for another repository or with a pagination header cannot authorize manifest deletion.
