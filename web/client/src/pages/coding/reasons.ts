const reasons = new Map(Object.entries({
  no_room: "There is no room for the sandbox. Try again when capacity frees up, or ask your operator for more room.",
  quota: "The project reached a limit. End an unused sandbox or ask your operator to raise the limit, then try again.",
  key_gone: "The model key is no longer available. Choose another key for your next message.",
  repository_gone: "The repository is no longer connected. Reconnect it from Coding tasks, then try again.",
  branch_gone: "The base branch is gone. Restore it or start a task on a different branch.",
  template_gone: "The sandbox template is no longer available. Ask your operator to restore it, or start a task in another location.",
  sandbox_failed: "The sandbox could not start. Try again or ask your operator to check the location.",
  patch_conflict: "The saved patch could not be applied. Download it to review locally, or start a new task.",
  suspended: "The project was suspended or scheduled for deletion. Once it is active again, send a follow-up to continue.",
  permission_lost: "The person who started the run can no longer manage this project. Send the next message yourself to continue.",
  coding_disabled: "Coding tasks were switched off for this project. Ask your operator before starting another run.",
  start_lost: "The start could not be confirmed. Check any saved change and send a follow-up to try again.",
  sandbox_ended: "The sandbox ended before the run finished. Check any saved change and send a follow-up if needed.",
  time_limit: "The run reached its time limit. Review any saved change and send a follow-up to continue.",
  agent_failed: "The run failed. Read the last output below, if available. Check the key and model before trying again.",
  interrupted: "The run was interrupted. Check any saved change and send a follow-up to continue.",
  binary: "The change includes a binary file. Ask for changes to text files only.",
  mode: "The change includes an unsupported file mode. Ask for ordinary text files or executable scripts only.",
  name: "A file name is not supported. Ask to use simple file names and avoid reserved paths.",
  collision: "File names conflict on some systems. Ask for distinct names, not names that differ only by case.",
  twice: "A file appears more than once in the patch. Ask for a smaller, simpler change.",
  "too-large": "The patch is too large to save. Ask for a smaller change.",
  "too-many": "The patch changes too many files. Ask for a change limited to fewer files.",
  format: "The patch could not be read. Try again with a smaller, simpler change.",
  secret: "The change contained a credential and was not saved. Review the key and repository access before trying again.",
}))

export function reasonText(code: string) {
  return reasons.get(code) ?? `The run ended with reason ${code}. Check any saved change before trying again.`
}
