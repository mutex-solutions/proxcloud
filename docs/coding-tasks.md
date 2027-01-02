# Coding tasks for operators

With coding tasks a customer connects a GitHub repository, stores an API key of a model vendor and gives a coding agent
a task. The agent works in a disposable [managed sandbox](managed-sandbox.md#coding-task-runs) of the customer's project.
The customer reads the change, and the portal then opens a draft pull request. The feature is off until you name projects
in the switch.

The customer's guide is in the console under `/docs/guides/coding-tasks`, the routes are in [api.md](api.md#coding-tasks),
and who can read what is in the [security model](security-model.md).

## Before you offer it

- **Claude Code stands under Anthropic's own terms.** It is not open source. Read
  [Anthropic's legal page for Claude Code](https://code.claude.com/docs/en/legal-and-compliance) and decide whether you
  may offer it to your customers before you install its template. To leave it out, leave `claude` out of the provider's
  templates: an agent is offered only where its template is. Codex, OpenCode and the DeepSeek Harness are open source
  (Apache-2.0 and MIT).
- **Customers bring API keys.** The portal takes no sign-in tokens of the vendors, and model use is between the customer
  and the vendor. Customers pay you for the sandbox time alone, at the project's normal sandbox price.
- **The sandbox reaches the internet.** It has to reach github.com, the package registries and the vendor: `api.anthropic.com`,
  `api.openai.com`, `openrouter.ai` or `api.deepseek.com`. The API itself has to reach `api.github.com` and `github.com`.

## Switching it on

1. **Sandboxes.** The projects need a live sandbox provider ([managed-sandbox.md](managed-sandbox.md)).
2. **Templates.** The agents `claude`, `codex` and `opencode` need the built-in template of the same name. New providers have
   them. For an older one open it in **System > Cloud providers**, choose **Add this release's templates that are missing**,
   review the list and save. The DeepSeek Harness needs the template `dsh`, which a release offers only once its image is
   pinned in `deploy/templates/images.yaml`. Until then it is not in the customer's form.
3. **Room.** A run takes 2 vCPU and 4 GiB, or the provider's lower limit for a sandbox, for 10 to 60 minutes. A project can have
   two at a time. A run that finds no room fails with the reason and does not wait for it, so plan free room on the sandbox
   nodes for the runs that you expect together, or let the node group grow. The agents' images are pulled at their first
   start on a node, which makes that start slower.
4. **GitHub App.** Register an App for the purpose `agents` under **System > Integrations**, with **Contents: write** and
   **Pull requests: write** and nothing else
   ([how](github-app-registration.md#offer-repository-selection-for-coding-tasks)).
5. **The switch.** Set [`PROXCLOUD_CODING_PROJECTS`](configuration.md#coding-tasks) to project IDs with commas between them,
   or to `*` for every project. The portal's secret-encryption key must be set, otherwise the API does not start. Give every
   replica the same value and restart the API.

   ```sh
   # Compose: in .env, then docker compose up -d api
   CODING_PROJECTS=<project id>,<project id>
   ```

   ```yaml
   # Helm
   api:
     extraEnv:
       - name: PROXCLOUD_CODING_PROJECTS
         value: "<project id>,<project id>"
   ```

Then open a project that you named as a customer with manage access: **Platform > Coding tasks** is in the menu and says what is
still missing. Run one small task in a throwaway repository before you tell customers.
[`test/agents/coding_lab.py`](testing.md#the-drill-of-coding-tasks) checks a whole site.

## Switching it off

Take the projects out of the switch and restart the API. Their menu entry goes and every route answers `404`.

- While the switch still names another project, the workers stay and end the runs of the projects that you took out with the
  reason `coding_disabled`.
- With an empty switch no worker runs. A sandbox that still works ends at its own timeout, at most 65 minutes after its start,
  and is billed until then. To avoid that, wait until no run is left (the first query below).
- Tasks, texts and keys stay in the database and are there again when you switch it back on. They go when the customer's project
  is deleted, also while the switch is off.
- To stop new runs alone for a while, close `sandbox` under [New resources](api.md#new-resources). That closes every new
  sandbox, not only these.

## What is kept where

| What | Where | Until |
|---|---|---|
| Task: title, state, repository, branch, agent, IDs | `coding_tasks`, readable | The customer deletes the task, or the project goes |
| Messages, the agent's last words, the change | `coding_texts`, encrypted with the portal's key | The same |
| Model keys | `coding_keys`, the value encrypted | The customer deletes the key, which is refused while a run uses it, or the project goes |
| Connection to GitHub | `github_agents_links` and, during a connection, `github_agents_flows` | The selection is emptied, or the project goes |
| Queue | `durable_job`, kind [`coding.turn/v1`](durable-jobs.md): IDs only | The clean-up of finished jobs |
| The repository, the agent's working files, the model key in use | In the sandbox | The end of the run |
| Who started, stopped and published | Audit log, without texts | As every audit event |

A backup of the database has all of it, the encrypted values too. Without the portal's encryption key nobody can read them.

## Publishing limits

Each API replica handles two draft requests at a time, including requests waiting for the same task. Further requests get
`503` with `Retry-After`. A request has five minutes to finish. The portal checks up to 4 MiB per file before and after
the change and keeps at most 64 MiB of distinct file contents to upload per draft. Customers can download the patch
instead if the change exceeds these limits.

A failure during the first attempt to prepare Git objects leaves the task open. Once the portal attempts to create the
branch, retry with the same digest and title. See [Review and publish](api.md#coding-tasks) for recovery after a refusal.

## When a run hangs

A run cannot hang for ever: the agent ends at its time limit, the sandbox at its own timeout, and a sweep every minute
closes runs that no job serves any more as `interrupted`: 10 minutes after the deadline, or after 30 minutes at the start.
To see where one stands:

1. **The state.** On the portal's database:

   ```sql
   SELECT id, doc->>'projectId' AS project, doc->>'state' AS state, doc->>'turn' AS turn, doc->>'sandboxId' AS sandbox,
          doc->>'deadline' AS deadline
   FROM coding_tasks WHERE doc->>'state' IN ('queued', 'starting', 'working', 'saving');

   SELECT key, state, attempts, next_at, lease_until, last_error FROM durable_job
   WHERE kind = 'coding.turn/v1' AND state IN ('pending', 'running', 'dead') ORDER BY created_at;
   ```

2. **What the state says.**

   | State | Look at |
   |---|---|
   | `queued` for more than a minute | Whether an API process with the switch runs at all. Each has four workers, and at most three start runs at the same time, so many starts together wait for one another |
   | `starting` for minutes | The sandbox: room on the nodes, the image pull, the provider's release gates. A start that fails ends the run with `no_room`, `quota`, `template_gone` or `sandbox_failed` |
   | `working` until the deadline | The agent itself. The customer reads its last words afterwards |
   | `saving` for minutes | Whether the API reaches the sandbox cluster. The sandbox is deleted after the change is stored, and a failed deletion is tried again |

3. **The sandbox.** It is in the namespace `sb-<project id>` of the sandbox cluster, with the task and the turn in its metadata:

   ```sh
   kubectl get sandboxes.agents.x-k8s.io -n sb-<project id> -o yaml | grep -B2 -A2 proxcloud-coding
   ```

   In it `/tmp/proxcloud-coding` has the run's files: `starts` with one line for each start of the agent, `events` and `errors`
   with its output, and `exit` once it has ended. They can hold the customer's code.
4. **The API's log** has `coding turn could not advance` or `coding turn sweep incomplete` when a step failed. It has no texts,
   and `last_error` of the job has a short code of the cause.

The customer can always press **Stop**. Deleting the sandbox ends the run as well, with the reason `sandbox_ended`. Do not edit
the rows, and do not replay the job: a replay is refused, because an agent must not be started twice for one message. The customer
sends a new message instead.

## Going back to an older version

Wait until no run is left before stopping the API. Otherwise a sandbox can keep running and billing until its timeout,
without saving the change. Let customers download the changes they still need.

Going back to a release before 0.20 requires restoring the portal database backup from before the upgrade
([Helm or installer](../deploy/charts/proxcloud/README.md#going-back-from-0200), [Compose](../deploy/compose/README.md#upgrade)):
an older version starts only on that backup. It has no coding tasks, saved changes or vendor keys. Upgrading again does
not bring them back. If you need those records, keep a separate, protected backup of the 0.20 database and retain its
encryption key before restoring.
