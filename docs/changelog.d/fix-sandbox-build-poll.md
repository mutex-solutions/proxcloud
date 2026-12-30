### Fixed

- A sandbox template build no longer fails or ends its usage record just because Kubernetes has not reported a pod phase yet or temporarily reports `Unknown`. Billing waits for a confirmed phase and resumes from the reported start time.
