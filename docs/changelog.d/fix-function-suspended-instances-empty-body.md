### Fixed

- **Functions: a suspended function shows no instance** (#684, refs #662,
  `internal/platform/project/cloud_function.go`). Right after a suspend the answer was `SUSPENDED` with
  `instances: 1`, the count the cluster keeps while it stops them. The function object now shows `0` from the moment
  the suspend has stopped its instances on record, in every answer that carries it. After a suspend that failed before
  the stop it goes on showing the instances that run, as before. Billing is not changed: it never read this number.
  Not verified on a lab.
- **Functions: an empty body and a value of the wrong type are told what is wrong** (#684, refs #662,
  `internal/platform/project/cloud_function.go`). Both were answered `400` "invalid request body", which is also what
  `update_function` got when it was called with nothing to change. The status stays `400`. An empty body now answers
  "the request body is empty: send a JSON object", and a value of the wrong type names the route's own key that holds
  it, as the route spells it ("`env`: invalid value"), never the value or the name of a variable or secret. Every other
  body that does not decode keeps the fixed words, because it may hold a secret.
- **Functions: the tool descriptions and the documentation say how a rollout is followed** (#684, refs #662,
  `internal/platform/mcp/tools_client.go`, `docs/managed-functions.md`,
  `web/client/src/docs/content/api/functions.md`). `create_function` names an interval for polling `get_function`
  (every few seconds) and says that a deployment that cannot start is `FAILED` after about two minutes.
  `update_function` and `rollback_function` say what their answer shows while the status is `DEPLOYING`: the image and
  configuration that serve, with the ones being rolled out in the newest deployment. `update_function` also says that
  a call with nothing to change is refused with `400`. No behaviour is changed by these texts.
