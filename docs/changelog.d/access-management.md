### Added

- **Access grants and groups.** Whoever manages the members can give a person or a group a level at the whole organization, one
  project or one Proxmox server, with or without an end, in the console under **Organization → Members** or through the API
  (`/organizations/{id}/grants`, `/project/{id}/grants`, `/organizations/{id}/groups`). Nobody can give more than they hold
  themselves, and a grant opens neither billing nor members. Groups are kept by hand or follow the organization's sign-in
  provider; a membership from the provider ends seven days after the person's last sign-in.
- The organization role `Basic` gives nothing by itself. Somebody with this role sees what was given to them and nothing else,
  and is not put into projects automatically. A custom role named `BASIC` stays a role of its own.
- Servers shared with a person are in the project switcher and, without a project, on the start page. A Viewer sees status,
  addresses and size; an Operator can also start, stop and restart the server. In a project the console leaves out the buttons
  that the caller's role or level does not allow.
- **Workload identity.** Pods of a managed Kubernetes cluster and GitHub Actions workflows can act as a
  [service account](../api.md#workload-identity) without a stored ProxCloud key: they exchange their own identity token for a
  project token that lasts one hour. The **Workloads** tab of a service account has the setup examples and shows the last use
  and the last refusal.
- Both are off until the operator switches them on in **System → Configuration**. Switching grants off stops new ones; existing
  ones stay and can be removed. `GET /organizations` and `GET /organizations/{id}` say what is on (`access`), and tell whoever
  manages the members whether the organization has an identity provider (`ssoConfigured`).

### Upgrade notes

- The upgrade changes nothing for your customers. Switch access grants or workload identity on only after every API replica
  runs 0.20.
- Going back to 0.19 needs the dump of the portal database from before the upgrade
  ([steps](https://github.com/mutex-solutions/proxcloud/blob/main/deploy/charts/proxcloud/README.md#going-back-from-0200)).
  Grants, groups and `Basic` memberships made since are not in it.
  If access grants were ever on, also run `deploy/scripts/before-0.19-remove-basic.sql` on the restored database.
