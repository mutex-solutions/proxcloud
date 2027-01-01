# Shared access

Somebody can give you access to a project or to one server without making you a member of the project. Your operator has to switch this on first.

## Somebody gave you access

Sign in with your own account. If you are new to the organization, accept its invitation first. The access itself needs no acceptance.

- **To a project:** it is in the project switcher like any other project.
- **To one server:** it is in the project switcher under **Servers shared with you**. If you have no project, the start page lists it after you sign in.

### What you can do in a project

| Level | What it allows |
|-------|----------------|
| Viewer | See the cloud resources |
| Editor | Create, change and delete them too |
| Full access | What an Editor can, and see credentials such as S3 access keys |

The console leaves out buttons your level does not allow. A form that is open when your access changes stays open, but it cannot be sent. Where one is left, the refusal names your level. You do not see the project's billing or its members.

Registry access tokens and sandbox API keys of your own are for members of the project whose role includes them. Access that was given to you does not count for these. Ask somebody who manages the members for a [service account](/docs/guides/project-access-tokens).

### What you can do with a shared server

Its page shows the status, addresses, size, organization, and until when you have access. As **Operator** you can also start, stop and restart it. As **Viewer** you can only look.

When the access ends or is taken away, the page says "You no longer have access to this server." Ask the person who gave it to you.
