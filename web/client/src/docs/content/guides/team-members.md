# Teammates and Invitations

Projects are meant to be shared. Anyone with the right permissions can invite a colleague by email; the colleague follows a link, accepts inside the portal, and is a project member from that moment on. All of this happens under **Organization → Members**.

## Inviting by email

1. Open **Organization → Members**.
2. In the invite area, type the teammate's **email address**.
3. Click **Send invite**. ProxCloud mails them a personal invitation link.

An invitation is valid for 24 hours. Until it is accepted it is listed under **Pending invitations** on the same page, with **Revoke**: a revoked invitation's link stops working, and you can invite the person again. If **Revoke** answers that the invitation was not found, the person may have accepted it first: look for them in the member list. A project owner or admin sees every pending invitation of the project; anyone else sees the ones they sent. Each pending invitation also has **Copy link**: if the email does not arrive, send the link yourself.

### When your site sends no email

Whether mail is set up is the operator's choice. On a site without it the Members page says so, and **Send invite** does not claim to have sent anything: the dialog shows the invitation link with **Copy link**, and the link stays available in **Pending invitations**. Send it to your teammate yourself. They can also do without the link: once they sign in with the invited email address, the invitation is waiting on their start page.

The link alone does not let anyone into the project. Accepting needs an account with the invited email address, and that address must be verified. On a site without mail the sign-in service cannot send a verification mail either: if the invitation does not show up after sign-in, ask your operator to create your account for that address in the operator console. The start page of an account whose address is not confirmed says so. On a site with mail you confirm it yourself: see [Confirming your address](#confirming-your-address).

The address is compared as you typed it, except for upper and lower case of plain letters: `Kate@Example.com` reaches `kate@example.com`, but `k.ate@example.com` or `kate+work@example.com` is another address, and so is any address that only looks the same. Someone signed in with another address who opens the link is told, with the invited address partly hidden (`k***@example.com`), to sign in with that one. **Switch account** signs them out of the sign-in service too, so the next sign-in can be the other account, and brings them back to the invitation.

If the person is already part of your organization, skip the email round-trip: use **Add to project** to attach an existing organization member straight to the current project. Pick the member, assign a role, and click **Add to project**.

## Inviting someone to the organization

To give someone a place in the organization itself, with an organization role, use **Invite to organization** on the Members page: type their email address, pick a role, tick the projects they should join (the project you are in is ticked; none ticked means the organization only; the list holds the projects you can see), and click **Send invite**. They become a member only when they accept, signed in with that address, which their account must have verified. The invitation is valid for 7 days, and on a site without mail the dialog shows its link to copy, as above. The answer is the same whether or not someone already has an account with the address, and the person is not in the member list until they accept.

Whoever may manage the organization's members also sees **Pending organization invitations** on the Members page: address, role, projects and expiry of each, with **Copy link** and **Revoke**. A revoked invitation's link stops working; you can invite the person again. Revoking follows the rule of removing a member: an invitation to the owner role is revoked by an owner only. Inviting the same address again replaces its pending invitation, so it follows the same rule.

You can send 20 invitations a minute, and 10 an hour to one address. After that, wait or use **Copy link** of the pending invitation. When someone is removed from the organization, its pending invitations to their address go too, and so do those to its projects: to bring them back, send a new one.

Giving a role other than member needs the right to manage roles, and nobody can give a role with more rights than their own. The admin role is given by an owner or admin only, because it opens every project of the organization. If the person who sent an invitation loses the right to give its role before it is accepted, accepting it fails: ask for a new invitation.

You can put people only into projects that you can see yourself. If you can no longer see one of them when the invitation is accepted, it is left out: the person joins the organization and the other projects.

A project invitation is checked again too: its sender must still be allowed to invite to the project when it is accepted.

In an organization that requires single sign-on, a project invitation to an address outside the organization's verified domains needs the right to manage the organization's members, not only the project's. A project owner can still invite colleagues at the company's address.

### Inviting a guest

If your organization signs in through Microsoft and allows [guests from other Microsoft tenants](/docs/self-hosting/sso#guests-from-other-microsoft-tenants), people of a partner company can sign in with their own company's Microsoft account:

1. Your Entra administrator invites the person into your Microsoft tenant.
2. You invite the same address with **Invite to organization** and tick the projects. A project invitation alone does not let a guest in for the first time; once they have signed in, it works like any other.
3. The guest opens the link, chooses **Sign in as a guest with** your provider, and accepts.

After accepting, the guest sees an address to keep for later visits, `/sso/…` on your portal. It is also on their account page, and on your **Single sign-on** page. The Members page shows **Guest** next to the name.

One address is one account. Someone who already has an account with the address signs in to it as before, and you invite that account. A guest can take invitations only from your organization and its projects, so another organization invites them under another address.

## Accepting an invitation

The invitation email, or the link you copied, is a deep link into the portal (`/join-project?invite-token=…`, or `/join-organization?invite-token=…` for an organization invitation). When the recipient opens it:

1. They sign in with the invited address. The sign-in page offers only ways that prove the address: **Continue with Google** where the site has it, or a password account. After the sign-in they are back on the invitation. A new password account [confirms its address](#confirming-your-address) first.
2. The portal presents the invitation with the project's name and two buttons: **Accept invite** or **Decline**.
3. Accepting makes them a member and drops them straight into the project. Declining throws the invitation away. Accepting joins the project and its organization together: if the project cannot take them (it is suspended), they join neither.

![Current invitation screen with a synthetic project invitation and Accept invite / Decline controls](/docs-img/join-project-accept.png)

### Confirming your address

Someone who registered with a password has not shown yet that the address is theirs, so the invitation page asks them to confirm it. On a site that sends email:

1. Click **Confirm email address**, then **Send verification email** on the sign-in service's page.
2. Open the link in the mail within a few minutes, in the same browser. You come back to the invitation and can accept it.

If the invitation went to another address than yours, the page says **Another account is needed** instead, and shows the first letter and the domain of that address. Click **Switch account** and sign in with it.

If you opened the link on another device, go back to the invitation and click **Confirm email address** again: no second mail is sent, and you can accept. The start page has the same button. Setting a new password with **Forgot password?** does not confirm the address.

Without the button, the site sends no email, or you signed in through a provider that does not vouch for the address: ask your operator to create an account for it.

## Roles and permissions

Every project member has one of two project roles, shown and editable on the Members page:

| Project role | Typical rights |
|------|----------------|
| OWNER | Full control: the project, its members, and its resources |
| MEMBER | Work with the project's cloud resources, as their role in the organization allows |

The role in the organization is separate: OWNER, ADMIN, MEMBER, `Basic`, or a custom role. An owner or admin of the organization manages all its projects.

When your provider has switched on access grants, choose `Basic` for someone who should not get any permissions from organization membership alone. They can see the organization's summary, but not its member list or billing profile. Joining as `Basic` does not add them to any project, even if the invitation names projects. See [Access and groups](/docs/guides/access-and-groups) for giving a person or a group access to a project, one server or the whole organization, with an end date.

Only someone who holds everything a project owner holds can make a member an owner, change an owner's role or remove an owner: a project owner, an owner or admin of the organization, or someone whose custom organization role holds the same permissions. Someone who may only manage the project's members adds and removes regular members; the Members page does not offer them the owner role.

New invitees arrive as a regular member. That lets them create and manage cloud resources, but **not** rename or delete the project, invite anyone else, or remove members — those stay with owners and admins. If your operator has enabled custom roles, you'll find them under **Organization → Roles**. A role's name starts with a letter and holds letters, digits and underscores only; it is stored in upper case (`BILLING_VIEWER`). Members keep the name of a role that was deleted, without its rights. Give them another role, and revoke pending invitations with that role, before you create a role of the same name.

### When something is refused

A message that you do not have permission says what is missing: the permission, the project or organization it is missing on, your own role there, and which roles can give you another one. For example: *It needs project:delete on the project shop. Your role in the organization Example Ltd is MEMBER, which does not hold it. An owner or admin of the organization can give you a role that does.* It does not say who those people are; look up the owners and admins on the Members page. A program reads the same from `errors.details` of the API's answer.

"Your access could not be checked right now" is something else: nothing was refused and your role is as it was. Try again in a moment.

## Removing members

Owners and admins can remove a regular member from the project whenever needed, via **Remove from project** on the Members page. Set the role of a project owner to member first; an owner who already left the organization can be removed directly. Removal cuts off project access at once; it does not delete the person's account or touch their membership in other projects.

The person's project access tokens, sandbox API keys and registry tokens for the project end with it, and with a removal from the organization those for all its projects. They stay ended when you add the person again: they create new ones. [Credentials of a service account](/docs/guides/project-access-tokens#when-a-member-leaves) go on, whoever created them.

Every membership change — invites sent, accepted, declined or revoked, members added or removed, roles changed — is written to **Organization → Audit log**, for the organization and for its projects. The page shows who made the change and when. The person it was about, with the old and the new role, is in the log's JSON format (`GET /api/v1/organizations/{id}/audit/export?format=json`). Owners and admins of the organization can read and export it, and so can anyone whose custom role has the permission **View audit logs** (`organization:audit`). Other members do not see the page.
