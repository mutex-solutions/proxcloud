# Coding tasks

**Platform → Coding tasks** lets a coding agent change a copy of your GitHub repository. You describe the change, the agent works in a sandbox of your project that is deleted afterwards, and you read the result. Nothing reaches GitHub until you have read the change and asked for a draft pull request.

Coding tasks are offered only where your operator has enabled them. If the menu has no **Coding tasks** entry, ask your operator. You need manage access to the project, for reading too.

## What you need

- **A GitHub repository** in which you may push, and the right to install a GitHub App on it. Only github.com works.
- **An API key of a model vendor.** You get it from the vendor, and the vendor bills you for the model. A subscription or a sign-in token does not work: a value that begins with `sk-ant-oat` is refused.

| Agent | API key of | Model |
|---|---|---|
| Claude Code | Anthropic | Optional |
| Codex | OpenAI | Optional |
| OpenCode | Anthropic, OpenAI, OpenRouter or DeepSeek | Required, as `provider/model`. The provider must be the vendor of the key |
| DeepSeek Harness | DeepSeek | Default only |

The form offers the agents that your operator has installed at the location. Without a model, the agent uses its own default. For `dsh`, the form hides the model field and the API rejects a nonempty `model`.

**Tiếng Việt:** Với `dsh`, chỉ có thể dùng mô hình mặc định. Biểu mẫu ẩn trường chọn mô hình và API từ chối giá trị `model` khác rỗng.

## Connecting a repository

1. Open **Coding tasks**. Under **GitHub repositories** select **Install GitHub App**. If the App is already installed for your account or organization, select **Connect an existing installation**.
2. Confirm at GitHub. You come back to the console.
3. Choose the repositories that this project may use and save.

Everybody who can manage the project can start tasks on these repositories. The connection stands on the person who made it: when that person can no longer push to the repository or leaves the project, somebody else has to connect it again. This list is separate from the one for function builds.

## Adding a model key

1. Under **Model keys** select **Add key**.
2. Choose the vendor, give the key a name and paste it.
3. Select **Save key**.

The key is stored encrypted and is never shown again. It belongs to the project, not to you: everybody who can manage the project can start tasks with it. Make a key for this purpose alone, with a spending limit.

A key that a run uses cannot be deleted: wait for the run to end, or stop it first. Without the key the portal could not check the run's change for it, and the change would be lost. Deleting a key here does not end it at the vendor. End it there too, and do that first when somebody else may have the key.

## Starting a task

1. Select **New coding task**.
2. Choose the repository and the branch to start from, the agent, the key and, where needed, the model.
3. Set the **Time limit**: 10 to 60 minutes, 30 unless you change it.
4. Write the **Task**. Say which files matter, what must stay as it is, and how to check the result, for example the command that runs the tests.
5. Read **Cost and limits** and select **Start**.

The agent does not ask questions during a run. It decides alone and then ends. A small task with a clear end gives a change that you can review.

| State | Meaning |
|---|---|
| Waiting to start, Starting the sandbox | The sandbox is being made and the repository fetched |
| Agent is working | You may close the page |
| Saving the change | The change is read from the sandbox, checked and stored |
| Ready to read | The run has ended. Read the change |
| Failed, Stopped | The page shows the reason. A change that could be saved is there |
| Published on GitHub | The draft pull request or the branch is at GitHub. The task takes no more messages |

While the agent works, **View sandbox** opens its sandbox in the list of sandboxes.

## Reading the change

The task's page shows the agent's last words and the change file by file, against the commit that the task began with. **Download patch** gives the same change as a file for `git apply`.

Read it as you would read code from a stranger. **Warnings** point at added lines that look like a credential, at hidden characters and at workflow files. No warning does not mean that the change is safe.

After a run that failed or was stopped, the page can still show the change of an earlier turn. The turn is written above the files.

## Creating the draft pull request

Select **Create draft pull request**, enter a title and confirm. The portal checks the change against the repository again, makes a new branch `proxcloud/<task>` and opens a draft. It never merges, and it never changes a branch that exists. Your CI can start on the new branch as on any other, so read the change first.

- **Workflow files.** A change under `.github/workflows` cannot be published from here. Download the patch and apply it yourself.
- **No drafts.** Where GitHub offers no draft pull requests for the repository, you get the branch and a link to compare it.
- **The base branch moved.** The draft is made on the commit that the task began with, and the page says so. Update the branch at GitHub.
- **No answer or busy.** Wait if asked, then retry with the same title and change. If preparation times out before the first attempt to create a branch, you can still send a follow-up or delete the task.
- **GitHub refused the draft.** Fix the permissions or repository rules and retry with the same title and change to reuse the branch. If GitHub still refuses on a retry after 15 minutes, you can send a follow-up or delete the task. The branch stays on GitHub. If the name is taken, check the branch and delete it only if you own it and no longer need it.

**Tiếng Việt:** Nếu hệ thống đang bận hoặc không trả lời, hãy chờ theo hướng dẫn rồi thử lại với cùng tiêu đề và thay đổi. Nếu hết thời gian chuẩn bị trước lần đầu tạo nhánh, bạn vẫn có thể gửi tin nhắn tiếp hoặc xóa tác vụ. Nếu GitHub từ chối bản nháp, hãy sửa quyền hoặc quy tắc của kho rồi thử lại với cùng tiêu đề và thay đổi để dùng lại nhánh. Nếu sau 15 phút bạn thử lại và GitHub vẫn từ chối, bạn có thể gửi tin nhắn tiếp hoặc xóa tác vụ. Nhánh vẫn còn trên GitHub. Chỉ xóa nhánh trùng tên nếu nhánh đó thuộc về bạn và bạn không còn cần đến nó.

## Sending a follow-up

Write in **Follow-up message** what should be different, and send it. The next turn starts in a new sandbox from the same commit with the last saved change applied. The agent does not remember the conversation of earlier turns, so say again what it must know. You can choose another key of a kind that the agent takes.

A follow-up has the time limit that you set at the start. A follow-up is possible until the draft pull request is made. After that, start a new task.

## Stopping and deleting

- **Stop** ends the run. A change that can still be saved is kept.
- **Delete task** removes its messages and its change from the portal. The branch and the pull request at GitHub stay. A task that still runs is stopped first; delete it again a moment later.

## What the agent can reach

The agent runs without asking before each step. Treat everything in the sandbox as readable by the agent and by the code that it runs.

- **Your repository.** The files at the commit that the task started from. The access to GitHub is taken away before the agent starts, and it was for reading this one repository only. The agent cannot push.
- **Your model key.** The agent needs it to work. The code in the repository, the packages that it installs, and everybody who can manage the project can read it while the sandbox runs.
- **The internet.** The agent reaches the model vendor, package registries and every other public address. Code in the sandbox can therefore send out your repository or the key. There is no list of allowed addresses.
- **Not your other resources.** The sandbox has no credentials of the portal or of your project, and nobody can connect to it from outside. Your private networks are not reachable from it, as for every sandbox.

Text in the repository, in an issue or on a web page can talk the agent into something that you did not ask for. Use a key with a spending limit, do not give it a repository that contains secrets, and read every change.

Your task, and the code that the agent reads, go to the model vendor under your contract with that vendor.

## What it costs

- **The sandbox** is billed like any other sandbox of the same size: 2 vCPU and 4 GiB, or less where your location's limit is lower, from the moment it runs until it is deleted. The form shows the price per hour before you start. Every follow-up is a new sandbox.
- **The model** is billed by your vendor to your key. The portal does not see that amount and cannot limit it.
- The task, its texts and the saved change cost nothing.

## Limits

| What | Limit |
|---|---|
| Time of a run | 10 to 60 minutes |
| Unfinished runs | 2 in a project |
| Tasks | 50 in a project. Delete old ones to make room |
| Turns of a task | 100, the first one included. Start a new task after that |
| Model keys | 20 in a project |
| A message | 32 KiB |
| A change | 200 files and 4 MiB, text files only |
| A changed file in the draft | 4 MiB before and after the change |
| Files to upload for a draft | 64 MiB in total, counting identical contents once |
| Draft requests | Two at a time per API replica, up to five minutes each |

Text files count as text even if `.gitattributes` marks them `-diff` or `binary`. If a change is too large to publish, select **Download patch**.

**Tiếng Việt:** Tệp văn bản vẫn được xử lý dưới dạng văn bản dù `.gitattributes` đánh dấu `-diff` hoặc `binary`. Mỗi tệp trước và sau khi thay đổi không được vượt quá 4 MiB. Tổng dung lượng tải lên tối đa là 64 MiB cho mỗi bản nháp, chỉ tính một lần cho nội dung trùng nhau. Mỗi bản sao API xử lý đồng thời tối đa hai yêu cầu tạo bản nháp, mỗi yêu cầu tối đa năm phút. Nếu thay đổi quá lớn, hãy chọn **Download patch**.

A run also counts towards the project's limits for sandboxes. When there is no room, the run fails with the reason; it does not wait.

## When a run fails

| The page says | What helps |
|---|---|
| There is no room for the sandbox | Try again later, or ask your operator for room |
| The project reached a limit | End a sandbox that you do not need, or ask your operator to raise the limit |
| The model key is no longer available | Choose another key for the next message |
| The repository is no longer connected | Connect it again under **GitHub repositories** |
| The base branch is gone | Restore the branch, or start a task on another one |
| The sandbox template is no longer available | Ask your operator, or start a task at another location |
| The run reached its time limit | Read what was saved and send a follow-up, with a longer limit in a new task if needed |
| The run failed | Read the agent's last words and its error output. Most often the key is wrong, its spending limit is reached, or the model's name does not exist |
| The run was interrupted, or the sandbox ended early | Read what was saved and send a follow-up |
| The change has a binary file, too many files, or is too large | Ask for a smaller change to text files |
| The change contained a credential | The agent wrote the key into a file, and the change was not stored. Replace the key at the vendor and say in the task that no key may be written |
| The person who started the run can no longer manage the project | Somebody else sends the next message |
| Coding tasks were switched off for the project | Ask your operator |
| The project was suspended | Ask your operator. Tasks of a suspended project can be read and deleted meanwhile |

## What is not offered

- Signing in with a subscription of a model vendor, and sign-in tokens.
- Watching the agent live, answering it during a run, or a terminal in the browser.
- Continuing the agent's own conversation in a follow-up, or sending a follow-up to an open pull request.
- Other git hosts, GitHub Enterprise Server, submodules, Git LFS and binary files.
- Your own images, sizes, setup scripts, schedules, or a list of allowed addresses.

To work with an agent by hand, start an ordinary sandbox from the template `claude` or `codex` (see [Sandboxes](/docs/guides/sandboxes)) and run the agent there. You then bring the code in and out yourself.

## A whole example with curl

The API takes a personal access token of yours with full scope; project access tokens are refused. Connect the repository and save a key in the console first. Set `API` to the address of the API, `PROJECT` to the project's ID and `TOKEN` to your token. The example uses `bash`, `curl`, `jq` and `uuidgen`.

```bash
set -euo pipefail
base="$API/api/v1/project/$PROJECT/coding"
api() {
  printf 'Authorization: Bearer %s\n' "$TOKEN" |
    curl --fail-with-body -sS --compressed -H @- -H 'Content-Type: application/json' "$@"
}

# The repository, a key of Anthropic, and a location that has Claude Code.
options=$(api "$base/options")
repository=$(jq -er '.data.repositories[0].id' <<<"$options")
place=$(jq -er 'first(.data.places[] | select(.agents | index("claude"))) | .serviceId' <<<"$options")
key=$(api "$base/keys" | jq -er 'first(.data[] | select(.kind == "anthropic")) | .id')

# Start. Keep the Idempotency-Key: the same request with the same key never starts a second task.
start=$(uuidgen)
body=$(jq -n --arg place "$place" --argjson repository "$repository" --arg key "$key" \
  '{serviceId: $place, repositoryId: $repository, branch: "main", agent: "claude", keyId: $key, minutes: 20,
    text: "Add a usage example to README.md. Change no other file."}')
task=$(api -H "Idempotency-Key: $start" -d "$body" "$base/tasks" | jq -er .data.id)

# Wait for the end of the run.
while state=$(api "$base/tasks/$task" | jq -er .data.state); do
  case "$state" in queued|starting|working|saving) sleep 10 ;; *) break ;; esac
done
echo "The run ended: $state"

# Read the change.
change=$(api "$base/tasks/$task/change")
jq '.data | {turn, files, warnings, canPublish, why}' <<<"$change"
jq -j .data.patch <<<"$change" | less

# Publish what you have read: the digest names exactly this change.
read -r -p 'Create the draft pull request? Type yes: ' answer
if [[ $answer == yes ]]; then
  draft=$(jq '.data | {digest, title: "Add a usage example"}' <<<"$change")
  api -d "$draft" "$base/tasks/$task/draft" | jq .data.pull
fi
```

`POST …/tasks/<task>/messages` with `{"turn": 1, "text": "…"}` sends a follow-up, `POST …/tasks/<task>/stop` stops the run, and `DELETE …/tasks/<task>` deletes the task.
