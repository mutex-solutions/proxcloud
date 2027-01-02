## 2026-12-31: Coding tasks on a linked GitHub repository

**What changed**
- **Two outside systems.** The context has GitHub.com and the model vendors. The customer's sandbox fetches one repository with a short-lived read-only token and reaches the vendor with the customer's key. Only the portal writes to GitHub.
- **Links.** The project's GitHub endpoints serve the purpose `agents` with its own App registration, flows and grants (`github_agents_flows`, `github_agents_links`), apart from those of builds and runners. A grant ends when the registration changes or the person who linked it loses the right to manage the project.
- **Store.** `internal/coding.Store` has the tables `coding_tasks`, `coding_texts` and `coding_keys`, made only where the feature is on. Texts and keys are encrypted and bound to their row. A start or a message writes the task, its text and the durable job `coding.turn/v1` in one transaction that holds the project's row.
- **Worker.** Leased workers in the API record the sandbox's ID before it exists and the dispatch before the agent starts, so a later worker can go on without starting the agent twice. It reads the project, the person and the repository grant again after the wait for the sandbox and before the dispatch. The key, the token and the prompt go in over the exec's stdin. The change is read with a Git directory of its own, checked and stored before the sandbox is deleted. A sweep closes turns that no job serves.
- **Change and draft.** A strict reader takes text files alone and names the patch by a digest. A person sends that digest back; under an advisory lock for the task the portal stores the intent, checks the patch against the base commit and the linker's push access, and only then asks for a write token. Fixed contents and a fixed date let a retry find its own branch and pull request, also after a late refusal has released the task.
- **Ends.** Project teardown removes the rows before the sandboxes, also where the feature was switched off again. While a deletion is only scheduled, no agent starts, and a turn whose agent has started is followed and saved.
- The built-in template `dsh` joins the images that the template workflow builds.

**Why:** What comes out of the sandbox is untrusted. One patch against a fixed commit is all that survives a turn, and what a person read is exactly what is written. The limits and the single start hold over several API replicas.

**Diagrams updated:** C1 system context; text of the container and component pages.

See [coding tasks](../../../coding-tasks.md), [durable jobs](../../../durable-jobs.md) and [the security model](../../../security-model.md).
