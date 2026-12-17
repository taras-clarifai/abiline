# Client installation

The client uses `abi-cli` and GitHub Actions to send requests to the [Abiline server](server-installation.md). The job ends once the server accepts the request. The runner needs neither OpenCode nor a model provider key.

If the Abiline server returns HTTP 429, `abi-cli` retries up to five times. Each retry waits for the longer of the exponential delay (1, 2, 4, 8 or 16 seconds) and `Retry-After`, plus up to one second of random jitter. If `Retry-After` exceeds one minute, the CLI reports the failure instead of retrying. When the task queue is full, the server returns HTTP 409 and `abi-cli` reports the failure without retrying.

## 1. Install `abi-cli`

Start with a [trusted Linux Actions runner](https://docs.github.com/en/actions/how-tos/manage-runners/self-hosted-runners/add-runners) labeled `abi` that can reach the server. Keep `RUNNER_TEMP` on a filesystem that supports hard links and private file permissions. `abi-cli init` uses a hard link to create its state file without overwriting an existing request.

Install `bin/abi-cli` from the server build on the runner's `PATH`, or build it from a reviewed Abiline checkout with Go 1.26:

```sh
make build
sudo install -m 0755 bin/abi-cli /usr/local/bin/
abi-cli --help
```

## 2. Configure GitHub Actions

In the repository that receives requests, [create a GitHub environment](https://docs.github.com/en/actions/how-tos/deploy/configure-and-manage-deployments/manage-environments) named `abi`. Restrict deployments to the protected default branch. Add `ABI_AGENT_API_KEY` from the server's `/etc/abiline/credentials.env` as an **environment secret**. Anyone with this key is trusted to supply prompts, context and a permitted task tag for a verified event.

Keep `GITHUB_PAT` and `TASK_ENCRYPTION_KEY` on the server. The workflows pass GitHub's short-lived, read-only job token to `abi-cli` as `ABI_GH_TOKEN` to collect context.

Set these **repository Actions variables** under **Settings > Secrets and variables > Actions > Variables**:

| Variable | Value |
|---|---|
| `ABI_ALLOWED_USERS` | Required. Space-separated GitHub logins, for example `alice bob`. Set this at repository level so GitHub can check it before assigning a runner. |
| `ABI_BOT_LOGIN` | Login of the account that posts results, if different from `abi`. The CLI ignores this account and GitHub `Bot` users to prevent reply loops. |
| `ABI_SERVER_URL` | Defaults to `http://127.0.0.1:8765`. For a remote runner, use a tunnel to loopback or an HTTPS reverse proxy. |
| `ABI_SOURCE_REPOSITORY` | Optional default [code repository](github-workflows.md#use-a-separate-code-repository) for new issue tasks. Defaults to the repository containing the issue. |
| `ABI_BASE_BRANCH` | Optional base branch for new issue tasks. Defaults to the selected repository's default branch. |
| `ABI_SUBMODULES` | Set to `true` to check out submodules recursively for new tasks. Empty or `false` skips them. |
| `ABI_TASK_TAG` | Optional default [server setup and cleanup tag](github-workflows.md#server-managed-task-tags), for example `postgres`. An issue description or comment can override it with an `abi-tag:` line. |

Match `ABI_ALLOWED_USERS` to `allowed_usernames` in the [server configuration](abiline.yaml). Both checks ignore case and match whole logins. An empty workflow list blocks all requests for work; an empty server list allows any verified author. Closure events do not require a mention or an allowed author.

## 3. Install the workflows

Copy these two files into `.github/workflows/` in your repository and commit them to the default branch. With the runner, environment and variables above, neither file needs editing.

- [abiline.yml](workflows/abiline.yml) handles [new issues](github-workflows.md#start-a-task-when-opening-an-issue), issue and PR comments, dispatches captured reviews and finalizes tasks when issues or PRs close.
- [abiline-review.yml](workflows/abiline-review.yml) lets you put a command in the body of a formal PR review. You can omit it if you only send commands in ordinary comments.

The per-event examples in [workflows/](workflows/) are for [separate issue and code repositories](github-workflows.md#use-a-separate-code-repository). Installing them alongside the standard workflows would handle the same events twice. For multiple repositories, you can [share the dispatch workflow across an organization](github-workflows.md#share-a-workflow-across-an-organization).

### Project instructions

Commit an [`AGENTS.md`](https://opencode.ai/docs/rules) at the root of the code repository for standing instructions such as build commands and testing requirements. OpenCode reads it from the task worktree, even when the issue lives in a separate repository.

Put instructions for a single request in the triggering command, for example `@abi Add pagination and include the test results in your reply.`

### Git submodules

Set the repository variable `ABI_SUBMODULES` to `true` or replace its line under `env: &client` with `ABI_SUBMODULES: "true"`. The server saves this choice when `abi-cli init` first reserves the task. Before running hooks, it checks out the pinned commits, including nested submodules. Follow-ups reuse the workspace.

Use HTTPS or relative submodule URLs. The server also converts `git@github.com:` URLs to HTTPS. For private GitHub submodules, grant the server's `GITHUB_PAT` read access to those repositories.

Follow-ups fetch new and updated submodule pins in an isolated controller checkout and verify the recursive checkout before running hooks. An existing local path at a new submodule location blocks synchronization. Moving or removing a populated submodule requires manual reconciliation to preserve local files and history.

### Why a PR review takes two runs

Ordinary issue and PR comments run against the default branch. A [submitted review](https://docs.github.com/en/actions/reference/workflows-and-actions/events-that-trigger-workflows#pull_request_review) runs against the PR merge ref, where the proposed changes can modify the workflow itself. The protected `abi` environment only releases `ABI_AGENT_API_KEY` on the default branch.

1. **Capture.** `abiline-review.yml` runs on a GitHub-hosted runner without Abiline credentials. The next run does not receive the original review payload, so this job uploads a small JSON artifact containing only the PR number and review ID. Nonmatching reviews produce an empty JSON object.
2. **Verify and dispatch.** When `Abiline review capture` completes, GitHub starts `abiline.yml` on the default branch via [`workflow_run`](https://docs.github.com/en/actions/reference/workflows-and-actions/events-that-trigger-workflows#workflow_run). A GitHub-hosted job checks the run and validates the untrusted IDs. GitHub schedules the trusted job only for valid IDs and an allowed reviewer. There, `abi-cli` fetches the PR and review from GitHub and verifies them against the run before submitting the request.

Keep the capture workflow's `name` in sync with `workflow_run.workflows` in `abiline.yml`. To try both runs, submit a review with inline comments and the review body `@abi Address my inline comments.` No follow-up comment is needed.

## 4. Try a request

From an allowed GitHub account, post a new comment on an open test issue:

> @abi Explain how to run this project's tests without changing any files.

Expect `POST /tasks/init -> 200` and `POST /tasks -> 202` in the Actions log. The job can finish while OpenCode is still working. Post `@abi task-status` to check progress. For this and other [task controls](github-workflows.md#control-a-task), expect `POST /tasks/control -> 204` and a skipped submit step. Check the issue for the result comment and progress label. Post a second work request to continue the task, then close the issue and check that `POST /tasks/finalize` returns `202`. To run the same cleanup and keep the issue open, post `@abi task-finish` instead.

For PR reviews, task tags and failed submissions, see [GitHub workflows](github-workflows.md).
