# Access and groups

Give a person or a group access to one project, one server or the whole organization, with or without an end date. Your operator has to switch this on. You then find the tabs **Access** and **Groups** under **Organization → Members**.

## Who can give access

- At a project, or at one of its servers: whoever may manage the members of the project.
- At the whole organization: whoever may manage the members of the organization.

You can give only what you hold yourself through your role, and the form offers only that. With fewer rights you can still see the list and remove access. Nobody gives access to themselves, and somebody who works through access given to them cannot pass it on.

If you manage the members of an organization and see none of its projects, the start page has a link **Access and groups** for that organization. If you are in a project of another organization, the link is on the Members page.

## Choose a level

| Level | What it allows | Where |
|------|----------------|-------|
| Viewer | View cloud resources, without credentials | Organization, project, server |
| Editor | Also create, change and delete resources, and get cluster logins | Organization, project |
| Full access | Also read S3 keys | Organization, project |
| Operator | View one server, and start, stop and restart it | Server |

No level lets anybody manage members, roles, settings, billing or Vault. For that, give a [role](/docs/guides/team-members#roles-and-permissions). Access is added to what the role of the person allows, and never takes anything away.

## Give access

1. Open **Organization → Members → Access** and choose **Give access**.
2. Pick a person or a group, and where. Access to the whole organization includes projects created later. If your role does not show you the members of the organization, you can pick the people of the project, or enter the user ID of somebody else. They find it on their account page. A group you cannot see is entered by its ID: whoever manages the groups copies it from the menu of its row on the tab **Groups**.
3. Choose a level and when it ends: no end, 1, 7 or 30 days, or a date. A date ends at 23:59:59 UTC.

Somebody has one level at each place. Giving access again there replaces the level and the end. **Change** does the same for a row of the list.

In the list of a project, a row marked **Inherited** comes from the whole organization. Change or remove it there: choose **Open organization list** in the row.

## Invite somebody who should see only one thing

A member of the organization can open the projects they are in and joins new ones. To show somebody only what you give them:

1. Choose **Invite to organization** and the role **Basic**. Basic sees nothing until you give access.
2. When they have accepted, give them access.

## Groups

A group is a list of members. Give the group access, and everybody in it has it. Whoever joins has it at once, and whoever leaves the group loses it with the next request.

On the tab **Groups**, choose **New group**, then **People** in its row to add and remove members. You can add somebody only if you could give them everything the group has. Deleting a group also removes the access given to it. The confirmation says how many grants that is.

When you take a role from somebody, check their groups too: they stay in them.

### Groups from your identity provider

If your organization signs in through [its own provider](/docs/self-hosting/sso), a group can follow a group there: enter its exact name in **Filled by the provider group**. The field is there once your organization has set up a provider. Nobody is then added or removed by hand. Setting, changing or clearing that name empties the group first.

People join and leave such a group when they sign in, and count for 7 days after that. Then the list shows **Lapsed**. That is normal. When they sign in again, they have the access again if the provider still names them in the group.

## When access ends

Access that has ended, or that you remove, stops with the next request. An ended row stays in the list as **Ended** until you remove it, or choose **Change** and a new end. Somebody who leaves the organization loses all access and leaves all groups. Invited again, they start without the access given to them and without the groups you filled by hand.

A group from your identity provider is different: if the provider still names them, their next sign-in after they rejoin puts them back in it, with its access. Remove somebody who leaves from the group at your provider too.

**S3 keys, cluster logins and passwords the person has seen go on working.** Replace them separately.

If your operator switches the feature off, access given before goes on. You can still remove it, but not give more. Whoever has the role **Basic** keeps it, and nobody else can get it.
