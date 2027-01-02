# Single Sign-On

ProxCloud delegates every sign-in to OpenID Connect and runs one customer realm in Keycloak. There are two kinds of SSO on top of that:

- **Per-organization SSO.** An organization connects its own identity provider (Microsoft Entra ID, Okta, Google Workspace, any OIDC or SAML provider) from the console, without involving you. This page covers enabling it and what it guarantees.
- **Platform-wide extras.** Social logins or a directory for everybody, added by you as realm configuration. See [Sign-in providers for everybody](#sign-in-providers-for-everybody).

ProxCloud manages each project's Proxmox VE resources with its own API token, so customers never need Proxmox accounts and nothing has to be federated toward the Proxmox clusters. The identity model itself is covered in [How Identity Works](/docs/concepts/identity).

## The issuer slots

The chart gives you three issuer slots, for two realms:

```yaml
auth:
  main:
    issuer: "https://id.example.com/realms/proxcloud"        # customers
  admin:
    issuer: "https://id.example.com/realms/proxcloud-admin"  # operators
  adminApi:
    issuer: "https://id.example.com/realms/proxcloud-admin"  # admin API
```

Keep them in different realms. A customer's identity provider then has no path to an operator account. The installer does this by default.

## Enabling per-organization SSO

It needs Keycloak (bundled, or your own with a service account) as `auth.main`. An installation with another OIDC provider leaves the feature off.

```yaml
auth:
  sso:
    enabled: true
    clientSecret: "<random>"            # or the key sso-client-secret in api.existingSecret
    reservedDomains: ["example.com"]    # your operators' email domain
keycloakConfigCli:
  enabled: true
```

The installer turns this on and generates the secret.

`keycloakConfigCli` adds these to the customer realm, from `files/keycloak-sso.json` in the chart. Apply the same file yourself if you run Keycloak separately:

- the client scope `proxcloud-sso`, which puts `idp`, `idp_groups` and `idp_groups_alias` in access tokens, and `entra_tid`, `entra_oid`, `entra_idp`, `entra_email` and `entra_edov` in those of people who have these attributes;
- the confidential client `proxcloud-idp-admin` with a service account, limited to `manage-identity-providers`, `view-identity-providers`, `query-users`, `view-users`, `manage-users` and `view-realm` (read only: it reads the sign-in flows and whether "Verify email" is on), plus the `kc-admin-api` scope Keycloak 26.8 requires for Admin API tokens;
- the user attributes `idp_groups`, `idp_groups_alias`, `sso_origin` (which organization's provider made the account; in no token) and the five `entra_` attributes, which only an administrator can see and edit, with **Unmanaged attributes** set to **Admin can view** so the API can read `idp_groups.<provider alias>` without letting users edit it;
- the sign-in flows `proxcloud first login` and `proxcloud post login` ([Sign-in providers for everybody](#sign-in-providers-for-everybody)), and the flow `proxcloud reset password` ([Password reset mail](#password-reset-mail)), which is in force only in the Keycloak ProxCloud installs;
- a fixed address: username editing off and the **Update Email** required action disabled, so a person cannot change the address of their account in Keycloak;
- first and last name optional, so a provider that sends no name shows no Keycloak page;
- `manage-account-links` taken out of the account role `manage-account`, and the required action **Linking Identity Provider** (`idp_link`) disabled, so nobody can link a provider to their account in Keycloak's account console ([below](#sign-in-providers-for-everybody)).

The file sets no mail server and names no identity provider. For the Keycloak ProxCloud installs, the chart and the Compose install add one more role to the service account, `manage-realm`: see [Password reset mail](#password-reset-mail).

Run Keycloak 26.8.3 or newer. It fixes CVE-2026-127227 (critical): with a post login flow on a provider, which ProxCloud sets on the sign-in providers for everybody, a person who signs in through that provider could become another user of the realm. The Compose install, the installer and the chart's bundled Keycloak (`keycloakx.image.tag`) run 26.8.4. A tag in your own values replaces the chart's, and a Keycloak of your own is yours to upgrade.

The domains of `api.selfUrls` are always reserved. `PROXCLOUD_SSO_ALLOW_INTERNAL_IDP` (`auth.sso.allowInternalIdp`) lets a provider live on `http` and on private addresses; it is for development only.

## Password reset mail

Keycloak sends the mail of **Forgot password?**, so the customer realm needs a mail server of its own.

The same mail server lets a person who registered with a password prove their address. The customer console offers **Confirm email address** on an invitation and on the start page, and Keycloak sends the mail. You have nothing to turn on: **Verify email** stays off, and the required action **Verify Email** is on in every realm unless somebody disabled it (**Authentication, Required actions**). Without a mail server, or with `auth.sso.enabled: false`, the console does not show the button.

### The Keycloak ProxCloud installs

This is the Compose install, the installer, and the chart with `keycloakx.enabled` and `auth.sso.enabled`. There is nothing to set in Keycloak:

- The customer realm gets the portal's mail server: the SMTP integration of the operator console (**System, Integrations**), else the `PROXCLOUD_MAIL_*` settings (`api.mail` in the chart). A change or a removal follows at once, and the API checks again when it starts and every 5 minutes.
- **Forgot password?** comes with the mail server and goes with it. Turn it off in Keycloak (**Realm settings, Login**) and it stays off until the mail server is removed and set again.
- **An account with a one-time code is asked for it** after the link of the mail, before the new password (the flow `proxcloud reset password`). Someone who lost the authenticator cannot reset the password: remove the authenticator in Keycloak (**Users**, the person, **Credentials**) once you know who is asking.
- For an account without a one-time code, whoever can read its mailbox can get in. A reset changes the password only: a provider somebody linked to the account before still signs in to it. The person can remove it in Keycloak's account console, under **Linked accounts**.
- Port 465 uses TLS from the start. On another port a mail server with a username must offer STARTTLS. Without a username, Keycloak hands the reset mail over unencrypted there: for a mail server outside your own network, use port 465 or a username. Keycloak checks the mail server's certificate itself: for a private CA, add the CA to Keycloak's truststore (`KC_TRUSTSTORE_PATHS`).
- Each change is in the audit log (`sso.realm_mail_updated`), without the password. Keycloak's admin API shows the password only masked.
- **Verify email** stays as you set it (off).
- The operators' realm is not changed. Its sign-in page has no **Forgot password?**: another operator, or the Keycloak admin, sets a new password there.

**A mail server you set in Keycloak by hand is not changed**, and neither is **Forgot password** then. It does not follow the portal's, also when both are the same server today: after a new password in the SMTP integration, type it in Keycloak too. **System, Sign-in providers** shows this while the portal has a mail server. To use the portal's instead, remove yours with Keycloak's command line, signed in as the Keycloak admin:

```sh
kcadm.sh update realms/<customer realm> -s 'smtpServer={}'
```

The API writes its own within 5 minutes. The other way round, edit the mail server in Keycloak (**Realm settings, Email**) and it is yours from then on, when something other than the password differs. Keycloak does not show the password, so ProxCloud cannot see that only the password was changed there: the next change of the portal's mail settings replaces it.

ProxCloud's service account needs the role `manage-realm` for this. The realm job gives it, in the customer realm only. With the chart, an installation without the job (`keycloakConfigCli.enabled: false`) has to give it by hand; until then **System, Sign-in providers** shows a warning. There, also bind the flow `proxcloud reset password` (step 3 below).

**With `auth.sso.enabled: false`** the API has no access to Keycloak, also not to the one the chart installs: nothing follows the portal's mail settings. A realm made before v0.17.1 has **Forgot password** on without a mail server. Turn `auth.sso.enabled` on ([Enabling per-organization SSO](#enabling-per-organization-sso)), or set the realm up as below, or turn **Forgot password** off (**Realm settings, Login**).

### A Keycloak of your own

ProxCloud does not change the realm's mail server or its sign-in settings. In the customer realm:

1. **Realm settings, Email**: set the sender, host, port, encryption and login of your mail server. **Test connection** sends a mail to the address of the admin account you are signed in with.
2. **Realm settings, Login**: turn **Forgot password** on. Leave it off while the realm has no mail server: the link would be there and no mail would come. With `keycloakConfigCli.enabled` the realm job turns it on, so set the mail server.
3. Keycloak's own reset flow lets a person with a one-time code set up a new one with the mail alone, without the old code. To have the old code asked, bind the flow `proxcloud reset password` from `files/keycloak-sso.json` (**Authentication**, the menu of the flow, **Bind flow**, **Reset credentials flow**).
4. Leave **Verify email** off, or read [What an address proves](#what-an-address-proves) first. When you turn it on, every user whose address is not verified is asked to verify it at the next sign-in.
5. Test it: open the customer console signed out, choose **Forgot password?**, enter the address of a test account and follow the link in the mail.

The service account `proxcloud-idp-admin` does not need `manage-realm` there: do not give it.

## What an organization does

Under **Organization, Single sign-on**, someone with `organization:manage_roles`:

1. Registers ProxCloud at their provider using the redirect URI (OIDC) or service provider metadata URL (SAML) shown on the page.
2. Adds their email domain and publishes the TXT record `_proxcloud-challenge.<domain>`. The domain counts once ProxCloud has seen the record.
3. Enters the discovery or metadata URL, the client ID and secret, how groups map to roles, and the default projects.
4. Optionally turns on enforcement, after naming a break-glass owner.

Their people then enter their work email on the sign-in page and land at their provider.

**Changing a provider.** The client secret, scopes, roles, projects and the rest can be saved again at any time, and saving reads the metadata again, so a renewed SAML certificate of the same provider comes with the next save. The protocol, the metadata URL, the client ID and the issuer (SAML: the entity ID) are fixed, because accounts are linked to them: `PUT /api/v1/organizations/{id}/sso` answers `409` for another one, also when the document behind an unchanged URL now names another issuer. Until then, and after the refusal, sign-in goes on with the configuration that was saved last. A save that another change of the same provider overtook also answers `409`: save again.

**Signatures.** Keycloak accepts a sign-in only when the provider signed it. For OIDC it checks the ID token with the keys the provider publishes. For SAML it checks the answer or the assertion with the signing certificates in the metadata; with several certificates marked for signing (`use="signing"`), any valid one counts. Of certificates without a `use`, Keycloak keeps only the last, and none beside one marked for signing: mark both during a change of certificates. SAML metadata without a signing certificate (none at all, or one for encryption only) answers `400`. The API turns the check on for a SAML provider in Keycloak that has it off, and its log says `did not check signatures; the check is turned on`. From then on Keycloak refuses answers that are not signed, or signed with another key than the certificates it holds. If the provider has no certificate, Keycloak refuses its sign-ins and the API log says `an organization's SAML provider has no signing certificate` every five minutes, until the provider is saved with metadata that names one, or is removed.

**A provider lost from Keycloak,** for example after a restore, is made again by the API within minutes, from the saved configuration and only while its metadata names the issuer it was saved with. If the log says that the issuer cannot be changed, remove single sign-on and add it again.

To move to another provider, or to correct one of these fields, remove single sign-on and add it again:

- The links to the old provider end, its sessions are refused, and enforcement is off until you turn it on again. Verified domains stay.
- The new provider has a new alias, so a new redirect URI (or service provider metadata URL) to register.
- A person who already has an account signs in to it once, with its password and its one-time code if it has one, before the new provider is linked ([The two sign-in flows](#the-two-sign-in-flows)). An account that only ever used the old provider has no password: its holder sets one with **Forgot password?**, or the operator sets one in Keycloak while the realm has no mail server.

**Roles on first sign-in.** ProxCloud looks at the person's groups in alphabetical order and uses the first one in **Group to role**. If none match, it uses **Default role** (`MEMBER` unless you choose another). You can assign `MEMBER` or a custom role whose permissions you hold in the organization. ProxCloud checks the default and all group roles when you change the mapping, verify a new domain, turn on **Add people on first sign-in**, or, while it is on, enable the provider or let in every guest of your tenant. You can still change other settings, such as the display name, without changing the mapping. If a permission is missing, ask someone who holds it and can manage roles to make the change.

**Default projects.** With **Add people on first sign-in** on, a person the provider signs in for the first time joins the organization with the role their groups give and also joins each default project with the project role Member. This happens once, at that first sign-in: changing the list later adds nobody to a project and removes nobody, and someone already in the organization is never changed. Only projects of the organization can be chosen; one deleted or moved to another organization since is left out. Through the API, `PUT /api/v1/organizations/{id}/sso` takes `defaultProjectIds`: a body without the field keeps the stored list, `[]` clears it, and an id that is not a project of the organization answers `400`. So does a project that you cannot see, unless it is in the stored list already.

**Access groups.** After an operator enables access grants under **Configuration**, go to **Organization, Members, Groups** and enter the provider group name or ID exactly as it appears in the configured groups claim. This is separate from **Group to role**: an access group gives only its grants, and its membership follows the provider on every sign-in, even with **Add people on first sign-in** off. You must be able to give every grant of the group to set its mapping. Changing the groups claim, enabling the provider, letting in guests or more of them, or verifying a new domain also requires those rights for every mapped group.

Before turning on access grants, apply the current realm configuration ([above](#enabling-per-organization-sso)). Keep the default client scope `basic` on the console client to send `auth_time`. ProxCloud installs the provider mappers at startup and checks them every five minutes, so existing providers do not need to be saved again. Users with an existing session should sign out and back in to update their groups. A missing claim or groups that cannot be confirmed as coming from the session's provider leave group membership unchanged.

Membership expires seven days after the last sign-in, not the last token refresh. Remove a person at the provider so their next sign-in does not restore access. For immediate removal of the group's access, remove its grant or clear the mapping, which removes all of its members. Deleting the provider clears its group mappings; map them again after setting up the replacement.

**Trust email from the provider.** It vouches for an address the provider says nothing about. An address the provider's ID token marks `email_verified: false` counts as not verified even with it on, unless the UserInfo answer has its own value (Keycloak 26.8.3 and newer), and ProxCloud refuses the session (`sso_domain_not_allowed`).

### Microsoft Entra ID

Create an app registration with a web redirect URI. Create a client secret. The discovery URL is `https://login.microsoftonline.com/<tenant-id>/v2.0/.well-known/openid-configuration`. Entra does not send `email_verified`, so keep **Trust email from the provider** on. To map groups, add a groups claim under Token configuration; Entra sends group object IDs unless you configure otherwise, and those IDs are what you enter in the mapping.

### Guests from other Microsoft tenants

A guest is somebody of another company whom you invited into your Microsoft Entra tenant (B2B collaboration). They sign in with their own company's Microsoft account, and their address is not in your verified domains. Without the setting below they are refused like any other outside address.

In Entra:

1. Invite the person as a guest, if they are not one yet.
2. In the app registration, open **Token configuration** and add the optional claims `email` and `xms_edov` to the **ID** token. `xms_edov` says that the guest's own company has verified the domain of the address; Microsoft sends it only together with `email`. Without it no guest gets in.
3. If the enterprise application has **Assignment required** on, assign the guest to it.

In the console, under **Organization → Single sign-on → Provisioning**, choose **Guests from other Microsoft tenants** and save. The choice is there once the provider is saved with the discovery URL of your own tenant; `common` and `organizations` stand for no single tenant.

| Setting | Who gets in |
|---|---|
| **Not allowed** | No guest. This is how every provider starts |
| **Only people you invite** | A guest whose address has a pending invitation to the organization. They join when they accept it |
| **Every guest of your tenant** | Every guest who passes the checks below. With **Add people on first sign-in** on, they join at once with the role and the default projects of everybody else; with it off, they get an account but see nothing until you add them |

Send the invitation with **Invite to organization** and tick the projects ([Inviting a guest](/docs/guides/team-members#inviting-a-guest)). A project invitation alone does not let a guest in. The invitation page has the button **Sign in as a guest with** your provider. For later visits give them the **Guest sign-in address**, which the setting shows: on the normal sign-in page their work email leads nowhere.

**What is checked.** At every sign-in: that Microsoft signed the person in to your tenant, which guest of your tenant it is (the object ID), and that the account lives in another company's tenant. At the first sign-in also the address: `xms_edov` must be true, and the address must be the same everywhere Microsoft states it. From then on the account belongs to that guest of your tenant, whatever happens to the address. Only the first address counts for invitations, and only for those of your organization and its projects.

**Who cannot come in as a guest:**

- guests with a personal Microsoft account, a Google account, a one-time code, or a SAML or WS-Fed sign-in: no Entra tenant stands behind their account;
- a person whose company has verified the domain of the address in this portal: they use their company's own sign-in;
- a person whose address has an account here already. They sign in as before; invite that account.

**What a guest can do.** What their role allows, like any member. The Members page marks them **Guest**. A guest cannot be a break-glass owner. An account holds one address and belongs to one organization's provider, so another organization that wants to work with the same person must invite another address. A guest reaches everything through this sign-in, also organizations of their own: while your provider does not let them in, they reach none of it.

| What happens | Result |
|---|---|
| You switch the setting to **Not allowed**, or disable the provider | Every session and API token of the guests is refused, on each API replica within a minute. Switched on again, they work again |
| A guest sets a password | Signing in with it is refused. They use the guest sign-in address |
| A guest leaves | Remove them on the Members page: their access to the organization ends, also with their API tokens. With every guest allowed and **Add people on first sign-in** on, also remove them in Entra, or they join again at the next sign-in |
| You remove a guest in Entra only | They cannot sign in again. A session lasts until it ends, and API tokens work until you remove the member |
| You delete a guest in Entra and invite them again | To Microsoft this is another guest, and the old account here stays closed to them. The operator deletes the old account first; then you invite the person again |
| A guest becomes an employee of yours | The account stays a guest's and is refused. The operator deletes it, and the person signs in as new |
| You remove single sign-on | The guests leave the organization and its projects, and their API tokens, project tokens, registry tokens and sandbox keys are deleted. Their accounts stay, as ordinary accounts whose address is not confirmed. First make somebody who is not a guest an owner. Somebody who was refused before can then open an ordinary account too, and has to confirm the address in the same way |
| You add single sign-on again, also to change the client ID or the URL | The former guests have ordinary accounts now and do not come in as guests (`sso_guest_has_account`). Either the operator deletes the account and you invite the person again, or the person keeps it: they set a password with **Forgot password?**, confirm the address with **Confirm email address**, and accept an invitation. The reset and the confirmation need a mail server in the customer realm |

**When a guest is refused.** The organization's audit log gets an event `sso.login_refused`, at most once an hour for each person, reason and API replica. While guests are allowed, the event of a refused first sign-in names the account and not the address, which nobody has proven. The **Audit log** page shows that a sign-in was refused, not why. The API does: `GET /api/v1/organizations/<id>/audit?action=sso.login_refused` has the code in `errorMessage` and the detail in `resourceMetadata.detail`.

| Code | Cause |
|---|---|
| `sso_guest_not_proven`, detail `address` | `xms_edov` or `email` is missing in the ID token or `xms_edov` is not true, or the directory has another address for the guest than the ID token. Check step 2 first. A corrected address counts [after about 15 minutes](#limits) |
| `sso_guest_not_proven`, detail `home` | The account does not live in another Entra tenant: a personal, Google, one-time-code or SAML account, or somebody who belongs to your own tenant |
| `sso_guest_not_proven`, detail `tenant` or `object` | The token names another tenant than the provider's, or no person of it |
| `sso_guest_not_invited` | No pending invitation of this organization to this address: it expired, was revoked, or went to another address |
| `sso_guest_has_account` | The address had an account before the first sign-in as a guest |
| `sso_domain_not_allowed` | Guests are not allowed, or the address is in a domain that an organization here has verified or that is reserved |
| `sso_idp_mismatch` | A guest used a password or another provider, or is not the guest of the first sign-in any more |
| `sso_required` | The guest's own company requires its provider for the address. This event is in that company's audit log |

### Okta

Create an OIDC web application with the redirect URI. The discovery URL is `https://<org>.okta.com/.well-known/openid-configuration`. To map groups, add a `groups` claim to the ID token and add `groups` to **Scopes**: `openid email profile groups`.

### Google Workspace

Create an OAuth client of type Web application with the redirect URI. The discovery URL is `https://accounts.google.com/.well-known/openid-configuration`. Google sends no groups, so everyone gets the default role. Google accepts any Google account at this client, and the verified-domain rule is what keeps others out: an address outside your domains is refused.

## What ProxCloud guarantees

Enforced in the API on every request, not only at login:

- **A domain has one owner.** A domain counts only after the DNS TXT check, and a unique index keeps it to one organization. A pending claim blocks nobody, so a domain cannot be squatted. Reserved domains can never be claimed.
- **A provider speaks only for its own domains.** A token from an organization's provider with an email outside that organization's verified domains is refused and creates no ProxCloud user, so nobody can invite the fake person by email. The one exception is [guests from other Microsoft tenants](#guests-from-other-microsoft-tenants), where the organization allows them: Microsoft vouches for the address, it counts in that organization only, and never in a domain that an organization here has verified.
- **Accounts do not change hands.** An organization's provider binds the person it first provisioned: that person stays with it. An organization's provider goes through the realm's `proxcloud first login` flow when the realm has it ([The two sign-in flows](#the-two-sign-in-flows)), which links an existing account only after a sign-in to it (or a finished [password reset](#password-reset-mail)), and an organization's provider linked to an account anyway cannot use it. A local account can be claimed only by the provider that owns the domain of its existing address. A provider you add for everybody binds nothing and is judged by the rules under "Sign-in providers for everybody".
- **The server behind a provider does not change.** Accounts stay linked to a provider's alias, so an alias keeps the protocol, metadata URL, client ID and issuer it was set up with. Another one needs a new provider, to which no account is linked yet.
- **SSO never creates an admin.** It cannot grant OWNER, ADMIN or a role that can manage members, roles or service accounts. This is checked when the mapping is saved and again when it is used, and an existing membership is never changed.
- **Provider metadata stays outside your network, at the time it is saved.** ProxCloud fetches discovery documents and metadata itself, refusing private addresses, and rejects a document that points at them. Keycloak then calls those URLs at every login, out of ProxCloud's reach, and a tenant controls their DNS: a name that resolved to a public address when saved can resolve to an internal one later. Only your network can close that, so **restrict Keycloak's egress**, see below.
- **Secrets stay encrypted.** The client secret is write-only and stored with `textcrypt`. SSO refuses to save one if no encryption key is configured.

Every configuration change, automatic provisioning, refused login and break-glass use goes to the audit log.

An email a provider asserts for a foreign domain still creates a Keycloak account during the broker login, because Keycloak runs before ProxCloud sees the token. The same holds for an account a [provider for everybody](#sign-in-providers-for-everybody) makes for an address in the verified domain of an organization that enforces SSO: that person can only come in through the organization's provider. ProxCloud removes both kinds of account every 5 minutes when they hold nothing else: no ProxCloud user, no password or other credential, no second linked provider. Until then the address's real owner sees "account already exists". Removing an organization's provider removes the first kind at once.

### Required: Keycloak egress policy

With per-organization SSO on, tenants choose URLs that Keycloak requests server-side (DNS rebinding makes the check at save time insufficient). Keycloak must not be able to reach anything internal:

- Allow egress to DNS and to the public internet on 443, and to the address and port of your mail server ([Password reset mail](#password-reset-mail)).
- Deny the pod network, the service network, the node and management networks, your Proxmox, TrueNAS and database addresses, and link-local (`169.254.0.0/16`, cloud metadata included). Keycloak's own database stays allowed.
- On Kubernetes this is a `NetworkPolicy` with an `ipBlock` of `0.0.0.0/0` and an `except` list on the Keycloak pods, which needs a CNI that enforces it. The chart does not ship one, since the ranges are yours. With another IdP the same applies to whatever brokers the logins.

### Enforcement

With enforcement on, everyone with a verified-domain address and everyone whose account that provider created must sign in through it. Their passwords stop working. ProxCloud deletes covered members' existing API and registry tokens. If it cannot delete them, enforcement stays off and the page shows an error: save it again.

New API and registry tokens from these members are refused with `sso_required`. Their sandbox API keys, including existing keys, return `403 sso_required`. Sandbox keys issued to service accounts keep working.

Each pull or push from the container registry gets a pass that is good for up to five minutes. One that was given out before stays good until it ends, and a transfer that has begun is not interrupted.

Enforcement does not reach a member whose email is outside the verified domains and who never signed in through the provider: an organization adds members by email without their consent, so it cannot decide how a person it merely added signs in elsewhere. Such a member keeps their password and tokens. To put every member behind the provider, give them addresses in a verified domain, or have them sign in through it once.

Up to two owners can be named break-glass. Their passwords, API tokens, registry tokens and sandbox API keys keep working while they remain owners. Their use is audited as break-glass: one event an hour for each person from each API replica, not one for each request. Operators live in their own realm and are never affected.

What enforcement does not cover:

- **Registry logins that belong to no person.** The login of a Kubernetes cluster (**Use in cluster**) and of a function goes on, so running workloads keep pulling their images.
- **Outside members with a managing role.** A member whose address is outside the verified domains and who holds a role with `organization:manage_roles` (`OWNER`, `ADMIN`, or a custom role with it) can change the SSO settings, enforcement included, without signing in through the provider. Give outside members `MEMBER` or a custom role without that permission.

### Disabling

An operator can stop any provider under **System, Organization SSO**. Its sessions are refused within a minute, enforcement stops applying, and the organization cannot turn it back on. The same page releases a domain after a dispute.

### Limits

- One provider per organization.
- A guest account belongs to one organization, and an account that exists cannot become a guest's.
- An address that only an organization's provider vouched for never counts as confirmed anywhere else. Somebody whom ProxCloud refused after a sign-in through the provider, and who then sets a password in Keycloak, is refused while the provider exists (`sso_idp_mismatch`), and has to confirm the address by mail after it is removed. An account whose address was confirmed before the provider was linked to it keeps that.
- On an upgrade to this version, ProxCloud cannot tell for older Keycloak accounts that are linked to an organization's provider and were never used here whether their address was confirmed in another way. It treats them as the provider's: they may have to confirm the address again.
- On the same upgrade: until then, an organization's provider could change the address of an account linked to it at a later sign-in, and with **Trust email** on the new address counted as confirmed. ProxCloud cannot tell such an account from others once it has been used here. If you do not trust every organization's administrators, look in Keycloak for users linked to an `org-…` provider whose address is not in that organization's domains.
- An account gets its address and name from an organization's provider at the first sign-in only. When the address changes at the provider, the person keeps signing in to the same account with the old address, so keep its domain verified. The operator can change the address of the account in Keycloak. Somebody who was refused because of a wrong address can sign in with the corrected one after ProxCloud has removed the refused account from Keycloak, about 15 minutes later. An account with a password or a second linked provider is not removed; the operator deletes it.
- Roles do not follow group changes after the first sign-in, and a person removed at the provider keeps their session until it expires. Set the realm's SSO Session Max to what you can accept.
- Prefer disabling to deleting a provider. Deletion permanently retires its platform-issued alias before removing Keycloak links, so retained brokered tokens are refused even if it was the last configured provider. Returning people use a new provider alias and sign in to their account once before it is linked. Cleanup failures stay retired; retry DELETE using an authorized non-retired local/break-glass session. Existing cached rules on other replicas can remain stale during a primary database outage; this is not a hard one-minute outage revocation SLA.
- A domain stays verified after the TXT record is removed.

## Sign-in providers for everybody

An identity provider you add to the customer realm yourself (Google, Microsoft, GitHub, any OIDC or SAML provider) is a way to sign in for every customer. It belongs to no organization. ProxCloud accepts its sessions next to per-organization SSO, under the rules below.

### Adding one

1. In the Keycloak admin console, open the customer realm, **Identity providers**, and add the provider with the client ID and secret you created at that provider. Register the redirect URI Keycloak shows there: `<customer issuer>/broker/<alias>/endpoint`. The operator console shows it too, under **System, Sign-in providers**.
2. Give it an alias that does **not** start with `org-`. That prefix is ProxCloud's own, for the providers of organizations. An alias in it is never looked up in the realm, so it never counts as a provider for everybody. Do not use one even while no organization has SSO: its sessions are then accepted without any check, and the accounts stay bound to that alias after you add the provider again under another one (the last rule under "What such a session may and may not do" says what to do then).
3. For Keycloak's own **Google**, **Microsoft** and **GitHub** kinds there is nothing more to set: ProxCloud sets the fields that decide safety ([below](#the-fields-proxcloud-pins)). For Microsoft, set **Tenant ID** to `consumers` (personal accounts only); ProxCloud never changes the tenant.
4. For any other kind (your own OIDC or SAML provider), set them yourself: **Sync mode** `Import`, so the provider sets the account's address once and cannot change it at a later sign-in; **Trust Email** on only for a provider that checks the addresses it sends (see [What an address proves](#what-an-address-proves)); under **Advanced settings**, **First login flow override** `proxcloud first login` and **Post login flow** `proxcloud post login`. `keycloakConfigCli` adds both flows to the realm.
5. Leave it enabled. There is nothing to configure in ProxCloud and nothing to restart: the API asks the realm about the alias, through the `proxcloud-idp-admin` service account of [per-organization SSO](#enabling-per-organization-sso). It accepts the sessions of a Google, Microsoft or GitHub provider once its Trust Email and sync mode have the pinned values, which ProxCloud sets at the latest at the next 5-minute check; until then they are refused (`sso_idp_disabled`). Keycloak adds a provider with Trust Email off, so a new Google provider always waits for that check. A provider of another kind is accepted from its first session.

The portal's own sign-in page shows **Continue with Google** for each provider in that list, and the press goes straight to the provider (Keycloak's page is not shown). **Continue** with an address whose domain has no organization SSO stays on the portal's page and offers the same buttons for that address, and **Use a password**. A sign-in that starts from an invitation link offers only providers that prove the address (Google) and the password page. `GET /api/v1/auth/providers` (public, no sign-in) lists the providers that get a button on the portal's own page: enabled, not hidden on the login page, of the Google kind, with Trust Email and sync mode at the pinned values. It answers `[{alias, name, kind}]`, read once a minute, and `404` with `auth.sso.enabled` off.

### The fields ProxCloud pins

On every instance of the Google, Microsoft and GitHub kinds outside `org-`, whatever its alias, ProxCloud sets these fields at API start and every 5 minutes, through the `proxcloud-idp-admin` service account:

| Field | Google | Microsoft | GitHub |
|---|---|---|---|
| First login flow | `proxcloud first login` | same | same |
| Post login flow | `proxcloud post login` | same | same |
| Sync mode | `Import` | same | same |
| Trust Email | on | off | off |
| Verify essential claim | `email_verified` = `true` | | |
| Pass login_hint | on | on | on |
| Account linking only, Store tokens | off | off | off |

- Each change goes to the audit log (`sso.platform_provider_pinned`), with the value it replaced.
- Client ID, secret, enabled, hidden, the Microsoft tenant and everything else stay yours.
- A flow is set only when the realm has it. Without it (the realm job has not run, or `keycloakConfigCli.enabled: false` and the file not applied) the provider keeps the flow it has, and the list below says so.
- Between two checks, a provider whose **Trust Email** or **Sync mode** differs from the table is refused like a turned-off one (`sso_idp_disabled`): a changed value could vouch for addresses or rewrite them. Accounts it made in that time keep the flag they got: the audit event names the provider.
- With **Verify email** on in the realm, ProxCloud turns Microsoft and GitHub providers off, audited: Keycloak would then prove, by a mail link, an address these providers never checked. Turn **Verify email** off and the provider on again to use it. Google stays on.
- Other kinds are not pinned and get no button on the portal's page.

**System, Sign-in providers** in the operator console lists every provider for everybody, read only: alias, kind, state (`On`, `Off`, or `Refused` when Trust Email or sync mode differs from the pinned value), whether it has a portal button, its redirect URI, the number of linked accounts and warnings:

- a flow of the realm job missing, or the service account unable to read the realm (`view-realm`);
- fields ProxCloud set back in the last 24 hours;
- Microsoft on a tenant other than `consumers`;
- a provider turned off because **Verify email** is on;
- password registration on while the realm has no mail server (an account registered with a password can then never prove its address);
- a mail server set in Keycloak by hand, which does not follow the portal's, or the portal's not in the realm yet ([Password reset mail](#password-reset-mail));
- a realm mail server while an organization's provider uses Keycloak's stock first-login flow, which then links an existing account by a mail link.

To stop a provider, turn it off or delete it in Keycloak. ProxCloud refuses its sessions within a minute, the ones already signed in included, with and without organization SSO. That ends sessions, and only those that name the provider. It does not end:

- **API tokens and registry tokens these accounts made.** A token acts as its owner and names no provider. It works until its owner deletes it or it expires.
- **On an installation where no organization has SSO: an MCP client's token without the `proxcloud-sso` scope.** Such a token does not say which provider the session came through, and with no organization SSO it is accepted on `/mcp` as long as Keycloak renews it. Sign these people out in Keycloak (the user's **Sessions** tab) to end it. Next to organization SSO such a token is refused (`sso_scope_missing`).

### The two sign-in flows

`proxcloud first login` runs the first time a person signs in through the provider:

- No account holds the address: Keycloak creates one and links the provider. No Keycloak page.
- An account holds it: the person signs in to that account once, with its password or a provider already linked to it, and its one-time code if it has one. Then the provider is linked. While the realm has a mail server, that page also offers **Forgot password?**: a reset finished in the same browser counts as the sign-in and links the provider. Opened in another browser, the mail resets the password and links nothing.
- The provider sends no address: an error page, and no account.

It never links on its own, sends no mail that links an account (only the reset mail a person asks for) and shows no profile page. Keycloak's stock `first broker login` flow shows a profile page and, once the realm has a mail server, links by a mail link.

Organizations' providers go through `proxcloud first login` too. ProxCloud names it when an organization saves its provider and moves older providers to it in the 5-minute reconcile, as soon as the realm has the flow. Until then (the realm job has not run, or `keycloakConfigCli.enabled: false` and the file not applied) they get Keycloak's stock flow: the API log says so and **System, Sign-in providers** shows the missing flow. ProxCloud never moves a provider back to the stock flow, also when it cannot read the realm's flows. **Trust Email** stays what the organization set: the domain check already limits what its provider can vouch for. If it is on in Keycloak for a provider whose organization has it off, the reconcile turns it off.

`proxcloud post login` runs after every sign-in through the provider and asks for the account's one-time code when it has one. Without it Keycloak does not ask. On the sign-in that links a provider, an account with a code is asked for it twice.

Keycloak's account console links nothing. In Keycloak 26.8 the role `manage-account`, which every account holds, is enough to link another provider there, so two settings close it: the realm job disables the required action **Linking Identity Provider** (`idp_link`), which is what the **Link account** button starts, and ProxCloud sets **Show in Account console** to **When linked** on organizations' providers and on Google, Microsoft and GitHub. **Linked accounts** then lists only the providers an account already has. A provider of another kind that you added yourself keeps its button until you set that field, but the button does nothing. With a Keycloak the realm job does not manage, disable the action yourself: **Authentication > Required actions**. A link somebody made there earlier stays; their account page in the portal lists it.

The job writes its flows again when it applies a changed realm file: to change one, copy it under another name. In the Keycloak ProxCloud installs it then also puts the realm back on `proxcloud reset password`.

### What such a session may and may not do

ProxCloud treats it like a password sign-in, on every request:

- **It is held to no domain.** The verified-domain rule is for an organization's provider. This one speaks for no organization.
- **Enforcement still applies.** A person whose address is in a verified domain of an organization that enforces SSO is refused (`sso_required`) and has to come through that organization's provider. Break-glass owners are exempt, as with a password.
- **It never opens an account an organization's provider created.** Such an account is bound to that provider. A session through a provider for everybody that was linked to it later is refused (`sso_idp_mismatch`), whether the organization enforces SSO or not. Otherwise a person removed at the organization's provider would keep a way in.
- **It joins nothing.** The first sign-in creates the ProxCloud user and nothing else: no organization and no project, also when the address is in a domain an organization verified and that organization adds people on first sign-in. Membership comes from an invitation the person accepts, from you, or from a first sign-in through the organization's own provider.
- **It binds nothing.** The account is not tied to this provider. The organization that owns the domain of the account's address can still take the account over with a first sign-in through its own provider, and from then on rule three applies.
- **Turned off or deleted means refused**, with `sso_idp_disabled`, also on an installation where no organization has SSO. An alias the realm does not hold is a deleted provider. So is a Google, Microsoft or GitHub provider whose **Trust Email** or **Sync mode** differs from [the pinned value](#the-fields-proxcloud-pins).
- **An alias that starts with `org-` and is not an organization's is refused** as soon as one organization has SSO. Before that it is accepted without a look at the realm, so turning the provider off or deleting it is not seen, and each account that signs in through it is bound to that alias. Adding the provider again under another alias does not release these accounts: through the new alias they are refused (`sso_idp_mismatch`), and nothing clears the binding by itself. They can sign in with a password you set for them in Keycloak. To open the new alias to them, remove the binding in the database, for the alias of your own provider only, never for an organization's: `UPDATE users SET doc = doc - 'ssoAlias' WHERE doc->>'ssoAlias' = '<old alias>';`

If the API cannot reach the Keycloak Admin API, it cannot tell these providers from unknown ones. Their sessions are then refused with `sso_unavailable` until it can. Password sessions, organization SSO and API tokens do not depend on that call.

With `auth.sso.enabled` off there is no guard at all, and none of the above is checked.

### What an address proves

ProxCloud does not check an email address itself. It reads the address and the `email_verified` flag from the token, and Keycloak sets that flag from what the provider said and from **Trust Email**. An address is only as proven as that provider proves it.

Invitations and adding a member by email match verified addresses only. With Trust Email on for a provider that hands out addresses it never checked, anyone with an account there can accept an invitation sent to an address that is not theirs. Leave Trust Email off for such a provider: its accounts then stay unverified. The way in for such an address is your **Create user** in the operator console (a fresh account with a temporary password), never ticking **Email verified** on an account somebody made themselves: that vouches for whoever made it. ProxCloud never treats an address as verified because of the provider it came through.

What each provider proves, with the pinned fields, for an address E it sends:

| Provider | Proves E | No account holds E | A verified account holds E | An unverified account holds E |
|---|---|---|---|---|
| Google, `email_verified` true | Yes. For an address that is neither gmail.com nor a Workspace domain, Google checked it once; Keycloak cannot tell the two apart, so it counts as proven too | New verified account | Linked after one sign-in to that account | Linked after one sign-in to that account; the link does not verify the address |
| Google, `email_verified` false or absent | No | Refused, no account | Refused, no link | Refused, no link |
| Microsoft personal account (tenant `consumers`) | No | New unverified account | Linked after one sign-in to that account | Same |
| Microsoft work or school account | Never | Tenant `consumers`: Microsoft's own page stops it. Another tenant (warned): new unverified account | Linked only after a sign-in to that account, never by address | Same |
| GitHub | No (Keycloak does not read GitHub's own check) | New unverified account | Linked after one sign-in to that account | Same |
| Password | Through your **Create user**, or when the person opens the link of the confirmation mail ([Password reset mail](#password-reset-mail)) | | | |
| An organization's provider | Only inside its verified domains | Created at the first sign-in | Linked after one sign-in to that account | Same |
| An organization's Entra provider, for a [guest](#guests-from-other-microsoft-tenants) | Only for invitations of that organization | Created at the first sign-in, if the organization allows the guest; never counts as confirmed | Linked after one sign-in to that account, and still refused as a guest (`sso_guest_has_account`) | Same |

"One sign-in to that account" is also a password reset finished in the same browser, while the realm has a mail server ([The two sign-in flows](#the-two-sign-in-flows)). A reset does not make an address count as proven.

No provider links an account silently: a second identity of the same provider is refused (the account already has one), an account with a one-time code is asked for it (in a reset too, with the flow `proxcloud reset password`), and an account an organization's provider made stays closed to the session (`sso_idp_mismatch`). Only a verified account sees and accepts invitations.

- Do not set a mail server in the customer realm while an organization's provider uses Keycloak's stock first-login flow: that flow then links an existing account by a mail link. ProxCloud does not set the portal's there either until the provider has moved off it. Do not turn on **Verify email** either: it proves addresses by mail, and ProxCloud turns Microsoft and GitHub providers off while it is on.
- Known issue: an invited address that Google does not vouch for (no Google account, or an account first made through Microsoft or GitHub) cannot accept the invitation on a site without mail. Create the account with **Create user** instead.

## Layering extras onto the bundled Keycloak

Since Keycloak sits in front of everything, these are realm configuration, not ProxCloud configuration:

- **Social logins** (Google, GitHub, …): add identity providers to the customer realm. They appear for every customer on Keycloak's sign-in page, and Google ones also on the portal's own page. How ProxCloud treats their sessions is in [Sign-in providers for everybody](#sign-in-providers-for-everybody).
- **Corporate directories for your own staff**: federate the operator realm with LDAP, Active Directory or a SAML2 provider.
- **2FA and passkeys**: enable TOTP or WebAuthn policies per realm.

The `keycloakConfigCli` job runs at every install and upgrade and applies a realm file only when it changed since its last import: keycloak-config-cli skips a file it has already imported unchanged. It never deletes identity providers (`IMPORT_MANAGED_IDENTITY_PROVIDER=no-delete`), so organization providers survive upgrades, nor authentication flows (`IMPORT_MANAGED_AUTHENTICATION_FLOW=no-delete`), so a flow made by hand stays. Set `keycloakConfigCli.enabled: false` once you own the rest of the realm configuration by hand.

### Run the realm job again

Because of that skip, a plain second run with an unchanged file repairs nothing, for example a flow or a role removed by hand. Run the job once with `IMPORT_CACHE_ENABLED=false`. It then writes what the realm file names again, so settings you changed by hand there (registration, the login theme) go back to the file's. With the chart (needs `jq`):

```sh
NS=proxcloud; JOB=proxcloud-keycloak-config-cli # your namespace and release
RUN=$(kubectl -n $NS get job $JOB -o json \
  | jq '.metadata={generateName:"realm-repair-"} | .spec.ttlSecondsAfterFinished=86400 | del(.status, .spec.selector, .spec.template.metadata.labels["controller-uid","job-name","batch.kubernetes.io/controller-uid","batch.kubernetes.io/job-name"]) | .spec.template.spec.containers[0].env += [{name:"IMPORT_CACHE_ENABLED",value:"false"}]' \
  | kubectl -n $NS create -f - -o name) &&
  kubectl -n $NS wait --for=condition=complete "$RUN" --timeout=10m
```

Kubernetes removes the finished Job after a day.

With Docker Compose, in the installation's `deploy/compose` directory: `docker compose run --rm -e IMPORT_CACHE_ENABLED=false keycloak-config`.

## The look of Keycloak's pages

Some sign-in steps stay on Keycloak's pages: typing a password, the one-time code, "this address already has an account", errors and expired links. They use the `proxcloud` login theme: Keycloak's own `keycloak.v2` pages with the console's colours, logo and title on top. The theme copies no page template, so a Keycloak upgrade brings its pages, and the fixes in them, unchanged.

The chart, the Docker Compose install and the installer mount the theme into the bundled Keycloak, and `keycloakConfigCli` selects it on the realms it writes when it applies a changed realm file (above): a login theme picked by hand stays until the realm file changes. The chart's `keycloakx.extraVolumes` and `extraVolumeMounts` carry the theme, and the two go together: your own replace the chart's whole, and your own `extraVolumes` without `extraVolumeMounts` leaves the chart's mount without its volume, so Kubernetes refuses the StatefulSet. Set both, with the theme's entries from the chart's `values.yaml` in them, or Keycloak falls back to its own look. A theme of your own mounted at `/opt/keycloak/themes/proxcloud` (admin docs, Login branding) takes their place instead, not a place beside them: Kubernetes refuses two mounts on one path.

With your own Keycloak, copy `deploy/charts/proxcloud/files/keycloak-theme/proxcloud` to `/opt/keycloak/themes/proxcloud` and choose `proxcloud` as the realm's login theme (Realm settings, Themes).

## Using an external IdP instead

Set `keycloakx.enabled: false`, fill in `auth.main.issuer` and `auth.admin.issuer`, and create the clients yourself (see [How Identity Works](/docs/concepts/identity) for the exact client requirements). With another OIDC provider in `auth.main`, leave `auth.sso.enabled` off: per-organization SSO needs the Keycloak Admin API.
