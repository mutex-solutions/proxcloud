## 2026-12-31: Project routes open to access grants

Routes that asked only whether somebody is in the project now ask through
`project.Service.GetProjectToView`, which also counts an access grant; the
project list and the event stream do the same. Billing, members, project tokens,
service accounts and Vault keep the question that ignores grants. Personal
sandbox keys and registry logins are made and used on rights held without one.
The project initializer reports the caller's cloud resource permissions.
