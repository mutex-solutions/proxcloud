## 2026-12-30: Verify private namespace policy and initial inventory

The private Vault client creates only missing project policies in a pending namespace, reads back the exact ACL and token role, and checks for existing KV or Transit entries before publishing the initial inventory. The private edge admits only the two fixed list shapes for that check. These checks do not enable the provider.
