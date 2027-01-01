### Security

- An open event stream (`GET /api/v1/events/{projectId}`) ends when its person loses access to the project or their account is being deleted, when the access token that opened it expires, and when its API token is deleted or expires. Before, it went on until the client left.
- An open server console (graphical or serial) closes within about 20 seconds after its person loses the permission to open one or the deletion of their account begins, and a console link that was given out before no longer opens. It also closes when the permission cannot be checked because the database does not answer: open it again from the server's page. Console links made before the update have to be opened again from the server's page.
