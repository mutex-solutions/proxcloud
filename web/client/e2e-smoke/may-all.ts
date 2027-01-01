// What GET /init/{project} says of somebody who may do everything with the project's cloud resources. Without it the
// console hides what changes them.
export const MAY_ALL = { currentUserPermissions: ["read", "manage", "api_access"].map((right) => `project:cloud_resource:${right}`) }
