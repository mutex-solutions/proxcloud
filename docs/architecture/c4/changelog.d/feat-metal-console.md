## 2026-12-31: Metal routes for signed-in operators

The Metal handlers of the Admin API are mounted a second time under `/api/v1/admin/metal`, for the page Physical servers of the operator console. Until now every operator step was a request with a machine credential.

**One set of handlers, two gates:** `adminapi.Handler.MetalRoutes` mounts the routes and leaves the authorization to its caller. The Admin API keeps its own gate. The console's API requires `admin:service:manage` for all of them, reads included. Requests, answers and errors have the shape of the Admin API on both.

**Audit:** the handlers write their own events with the signed-in operator as the actor. The general audit of the console's API skips these paths, so a change is recorded once and an exact repeat is not recorded.

**Boundary:** the site file is shown without the engine's user name and file paths. No answer carries a BMC login.

**Diagrams updated:** component catalog (`c3-components.md`).
