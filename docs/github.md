# GitHub Actions

## 1. Configure the server

During [server installation](server-installation.md#3-configure-the-server), choose a **GitHub App** to post and open PRs as a bot, or a **personal access token (PAT)** to act as a GitHub user. Keep the private key or PAT and `TASK_ENCRYPTION_KEY` on the server. Both options use the same Actions workflows.

For either option, grant **Contents**, **Issues** and **Pull requests** read and write access, and **Metadata** read access. Grant **Workflows** read and write only if Abiline should edit `.github/workflows/`. It does not need **Actions** write access.

### GitHub App

1. [Register a GitHub App](https://docs.github.com/en/apps/creating-github-apps/registering-a-github-app/registering-a-github-app) with the repository permissions above. Disable webhooks; Actions delivers the requests. Copy the numeric **App ID** from the app settings.
2. Select **Install App** and install it on the account that owns the repositories. Include the issue and code repositories in the same installation. Open **Configure** for the installation and copy the numeric **installation ID** from the end of the URL (`/settings/installations/78901234`).
3. In the app settings, select **Generate a private key**. Install the downloaded PEM on the server where only the service and administrators can read it:

```sh
sudo install -o root -g abiline -m 0640 /path/to/downloaded.private-key.pem /etc/abiline/github-app.pem
```

4. In `/etc/abiline/abiline.yaml`, replace the example IDs and logins:

```yaml
github:
  allowed_usernames: [alice, bob]
  app:
    id: 123456
    installation_id: 78901234
    private_key_path: /etc/abiline/github-app.pem
```

Leave `GITHUB_PAT` unset. Abiline obtains a one-hour installation token on demand, reuses it for the GitHub API and Git over HTTPS, and refreshes it before expiry. Restart the service after replacing the PEM.

If both `github.app` and `GITHUB_PAT` are set, Abiline logs an error at startup and uses the App. Even an ignored PAT must be different from the runner API key, encryption key and GitLab token. A blank or null `app` block, missing IDs or an unreadable or invalid key prevent startup. App authentication failures never fall back to the PAT.

### Personal access token

1. Sign in with a dedicated GitHub account or your own account and [create a fine-grained personal access token](https://github.com/settings/personal-access-tokens/new). Choose the repository owner, select the issue and code repositories and grant the permissions above. A dedicated account lets you review its PRs separately.
2. Set `GITHUB_PAT` in `/etc/abiline/credentials.env`. In `/etc/abiline/abiline.yaml`, omit `github.app` and set the allowed logins:

```yaml
github:
  allowed_usernames: [alice, bob]
```

### Allowed users

For either option, `github.allowed_usernames` applies across all selected repositories. An empty or omitted list allows **any verified non-bot GitHub author**. An allowed user can issue commands even if they own the PAT. For [both providers](server-installation.md#github-and-gitlab-on-one-server), keep the `gitlab` block too.

Return to [server configuration](server-installation.md#3-configure-the-server) to finish setup before installing the runner.

## 2. Install the runner

Register a [self-hosted Linux runner](https://docs.github.com/en/actions/how-tos/manage-runners/self-hosted-runners/add-runners) with the label `abi`. Restrict it to trusted workflows and use a separate OS account from the server. Keep `RUNNER_TEMP` on local storage that supports hard links and private file permissions.

Install `bin/abi-cli` from the server build on the runner's `PATH`, or build it from the same checkout with Go 1.26:

```sh
make build
sudo install -m 0755 bin/abi-cli /usr/local/bin/
abi-cli --help
```

## 3. Set the secret and variables

In the repository, [create an environment](https://docs.github.com/en/actions/how-tos/deploy/configure-and-manage-deployments/manage-environments) named `abi`. Restrict deployments to the protected default branch. Add `ABI_AGENT_API_KEY` from `/etc/abiline/credentials.env` as an **environment secret**. The workflows use the built-in job token to read GitHub data.

Under **Settings > Secrets and variables > Actions > Variables**, set these **repository variables**:

| Variable | Value |
|---|---|
| `ABI_ALLOWED_USERS` | **Required.** Space-separated logins, e.g. `alice bob`. Match `github.allowed_usernames`. An empty Actions list blocks all work requests. |
| `ABI_SERVER_URL` | Defaults to `http://127.0.0.1:8765`. For a [local socket](server-installation.md#unix-socket), use `unix:///run/abiline/abiline.sock`. For a remote server, use an HTTPS proxy or a tunnel to loopback. |
| `ABI_SOURCE_REPOSITORY` | Default `owner/repo` for new issue tasks. Omit to use the issue repository. |
| `ABI_BASE_BRANCH` | Base branch for new issue tasks. Omit to use the code repository's default branch. |
| `ABI_SUBMODULES` | Set to `true` to [enable submodules](#use-git-submodules) on new tasks or existing recurring issues. |
| `ABI_TASK_TAG` | Default [task tag](server-installation.md#task-tags) for new tasks, e.g. `postgres`. |

Both username lists ignore case. Leave `ABI_BOT_LOGIN` unset. The server recognizes Abiline's own replies by stored comment IDs and invisible HTML markers. Closures require neither a mention nor an allowed author.

## 4. Install the workflows

Copy these files into `.github/workflows/` and commit them to the default branch:

- [abiline.yml](workflows/abiline.yml) handles new issues, issue and PR comments, captured reviews, closures and merges.
- [abiline-review.yml](workflows/abiline-review.yml) adds commands in formal PR reviews. Omit it if you only use ordinary comments.

For [separate issue and code repositories](#use-a-separate-code-repository), install the standalone workflows instead. If you change `control_bot` on the server, replace `@abi` in the workflow filters and `--bot abi` in the CLI commands.

## 5. Try it

From an allowed account, post a new comment on an open test issue:

> @abi Explain how to run this project's tests without changing any files.

1. Check the Actions log for `POST /tasks/init -> 200` and `POST /tasks -> 202`. Check the issue for the result and progress label.
2. Post `@abi task-status`. Expect `POST /tasks/control -> 204`, a skipped submit step and a reply on the issue.
3. Close the issue and check for `POST /tasks/finalize -> 202`, or use `@abi task-finish` to keep it open.

For a task that opens a PR, check the **Development** sidebar for the [linked issue](https://docs.github.com/en/issues/tracking-your-work-with-issues/using-issues/linking-a-pull-request-to-an-issue). GitHub recognizes `Closes #42` or `Closes owner/tracker#42` when the PR targets the code repository's default branch. If the issue stays open after merge, check [**Auto-close issues with merged linked pull requests**](https://docs.github.com/en/repositories/managing-your-repositorys-settings-and-features/managing-repository-settings/managing-auto-closing-issues) under **Settings > General > Issues** in the issue repository.

See [task commands and issue options](tasks.md).

## Schedule a recurring issue

1. Put the [recurring request](tasks.md#recurring-issues) and `abi-keep-open: true` in the description of an existing open issue.
2. Copy [scheduled.yml](workflows/standalone/scheduled.yml) to `.github/workflows/` in the issue repository. Replace `42` with the issue number and adjust the cron schedule (Mondays at 06:17 UTC by default). Commit to the protected default branch.
3. To try it now, choose **Actions > Abiline recurring issue > Run workflow** on the default branch from an account in `ABI_ALLOWED_USERS`. Check the issue for the result.

`abi-cli run --issue 42` uses `GITHUB_REPOSITORY`, `GITHUB_RUN_ID` and the existing `abi` environment. The server reads the issue with its own GitHub credentials and uses GraphQL to verify the description and its editor for every new run. Set `github.allowed_usernames` explicitly to restrict who can write recurring requests. For a new task, the source defaults to the issue repository's default branch. Use `abi-repo`, `abi-tag` and `abi-effort` in the issue to configure it.

For [auto-merge](tasks.md#auto-merge), change the workflow command to `abi-cli run --issue 42 --auto-merge`. In the code repository, enable **Settings > General > Pull Requests > Allow auto-merge**, require checks on the base branch and give the App or PAT permission to merge. Abiline prefers squash, then a merge commit, then rebase. A required merge queue controls its own merge method.

GitHub can [refuse auto-merge](https://docs.github.com/en/pull-requests/how-tos/merge-and-close-pull-requests/automatically-merging-a-pull-request) if the PR is already mergeable, for example when there are no required checks. Abiline leaves the PR for manual review in that case.

## Request changes in a review

Add inline comments, then submit **Comment** or **Request changes** on the latest commit. Start the review body with a request:

> @abi Address my inline comments and run the API tests.

Expect two Actions runs: **Abiline review capture**, then **Abiline**. Keep the capture job on a GitHub-hosted runner without Abiline credentials. If you rename it, update `on.workflow_run.workflows` in `abiline.yml` to match the workflow name.

Inline comments alone, approvals, dismissed or superseded reviews, and reviews of older commits do not start work. If the submitted review body mentions `@abi` but Abiline skips it, look for an eyes reaction on the review and a linked `:zzz:` reply explaining why. Fork PRs are unsupported.

When quoting a task command in an issue, PR or comment, use backticks or a fenced code block. Abiline omits standalone commands such as `@abi task-start` from follow-up context but keeps surrounding text and Markdown examples.

## Use a separate code repository

Configure the runner, `abi` environment and variables in both repositories. Use the [standalone workflows](workflows/standalone/) **instead of** the main pair. Copy the files directly into each repository's `.github/workflows/`:

| Repository | Files |
|---|---|
| Issue tracker | [issue-comment.yml](workflows/standalone/issue-comment.yml), [issue-closed.yml](workflows/standalone/issue-closed.yml) |
| Code | [pr-comment.yml](workflows/standalone/pr-comment.yml), [pr-closed.yml](workflows/standalone/pr-closed.yml) |
| Code, for formal reviews | [pr-review.yml](workflows/standalone/pr-review.yml) and [pr-review-dispatch.yml](workflows/standalone/pr-review-dispatch.yml) |

Set `ABI_SOURCE_REPOSITORY` in the tracker or override it in the first issue request:

```text
@abi Add pagination tests.
abi-repo: my-org/backend
abi-tag: postgres
```

The result goes to the issue and the draft PR goes to `my-org/backend`. Put `AGENTS.md` in the code repository. An issue's `abi-tag:` overrides `abi-cli init --tag`, which overrides `ABI_TASK_TAG`.

## Use Git submodules

Set `ABI_SUBMODULES=true`. In the [scheduled workflow](workflows/standalone/scheduled.yml), include `ABI_SUBMODULES: ${{ vars.ABI_SUBMODULES }}` in the `abi-cli run` step's `env`.

For an existing recurring issue, start a new workflow run. Abiline initializes submodules in the clean workspace and saves the setting on the same task. Retrying an accepted CI run returns its original receipt. Omitting the variable or setting it to `false` later leaves submodules enabled, even after cleanup.

Include the task repository and its private submodules in the same Abiline App installation. If using a PAT, grant it read access to the submodules. Use HTTPS, `git@github.com:` or relative URLs. For a sibling repository, run `git submodule add ../api.git api` in the task repository and commit `.gitmodules` and the pointer.

Before each run, Abiline refreshes `origin/*` and `origin/HEAD` in every submodule, including nested ones. This works in reused workspaces without a hook or extra credentials. The refresh leaves checked-out commits and the index unchanged.

To advance direct submodules to their configured branch or the remote default, ask OpenCode to run both commands from the task repository:

```sh
git submodule update --remote --no-fetch --checkout
git submodule foreach 'git submodule update --recursive --no-fetch --checkout'
```

The second command checks out the nested pins recorded by each updated submodule. Both commands require the commits to be available locally. Abiline publishes the pointers only in the task repository.

If a local file or directory blocks a new submodule, move it before retrying. Reconcile moved or removed populated submodules manually.

## Share a workflow across an organization

In a private automation repository, [allow organization access](https://docs.github.com/en/actions/how-tos/reuse-automations/share-with-your-organization) under **Settings > Actions > General > Access**. Copy [abiline.yml](workflows/abiline.yml) into `.github/workflows/`. Replace its `on` block with:

```yaml
on:
  workflow_call:
```

Keep `environment: abi` on the trusted jobs so they use the calling repository's environment secret. [Environment secrets cannot be passed through `workflow_call`](https://docs.github.com/en/actions/how-tos/reuse-automations/reuse-workflows#using-inputs-and-secrets-in-a-reusable-workflow).

In each calling repository:

1. Grant access to the `abi` runner. Set up the protected environment and variables as above. Set `ABI_TASK_TAG` per repository if needed.
2. Keep `abiline-review.yml` for formal reviews. In `abiline.yml`, keep `on` and `permissions: {}`. Replace `jobs` with the following, substituting your repository and a reviewed full commit SHA:

```yaml
jobs:
  abiline:
    permissions:
      actions: read
      issues: read
      pull-requests: read
    uses: acme/automation/.github/workflows/abiline.yml@FULL_COMMIT_SHA
```

## Test without GitHub access

<details>
<summary>Check the CLI or simulate GitHub on a disposable VM</summary>

Use a fresh [test service](testing.md#check-the-installed-service) with a nonempty dummy `GITHUB_PAT`. Export the test `ABI_AGENT_API_KEY`. From the checkout, send a closure for an untracked issue:

```sh
(
  set -eu
  export ABI_SERVER_URL=http://127.0.0.1:8765
  export GITHUB_EVENT_NAME=issues
  GITHUB_EVENT_PATH=$(mktemp)
  export GITHUB_EVENT_PATH
  trap 'rm -f -- "$GITHUB_EVENT_PATH"' EXIT
  echo '{"action":"closed","repository":{"full_name":"local/fixture"},"issue":{"number":999}}' > "$GITHUB_EVENT_PATH"
  ./bin/abi-cli finalize
)
```

Expect `204`. To test a full task and [restart recovery](testing.md#check-failure-and-restart-recovery):

1. Serve [sample API responses](../pkg/server/flow_test.go) for `api.github.com` and a disposable bare repository for `github.com` over HTTPS on loopback. Use `git http-backend` with `http.receivepack=true`. Scope the test hosts file and CA bundle to the test units with `BindReadOnlyPaths=`. Retain the system CAs for model access.
2. Allow the test author. Configure a [task tag](server-installation.md#task-tags) named `fixture` with a cleanup script that records the task ID. Enable the four hooks. Have each run `mkdir -p .abiline` and append its name to `.abiline/hooks`. Restart the service.
3. Export `GITHUB_EVENT_NAME=issue_comment`, `GITHUB_EVENT_PATH` pointing to the comment payload and a dummy `ABI_GH_TOKEN`. Use a comment such as `@abi Add a usage example to README.` In a private directory, run `abi-cli init --tag fixture --state first.json`, then `abi-cli submit --state first.json`. Repeat the submission and compare execution IDs.
4. Check the pushed commit, draft PR, result, label and hook order: `after_create`, `before_run`, `after_run`, `before_publish`. Restart and submit a follow-up with a new event ID and state file. Check for the same task and session.
5. Mark the issue closed and run `abi-cli finalize` twice with the closure event. Verify cleanup ran once.

</details>

## Logs and recovery

If the server rejects a request, `abi-cli` prints the reason in the Actions log alongside the HTTP status and request ID. Check the HTTP status: `400` invalid input, `401` invalid key, `403` denied author or tag, `404` unknown target or event, `409` conflicting task, stale review, protected branch or full queue. Once the server accepts a request, check the issue or PR for the execution result.

When GitHub returns `408`, `409`, `429` or `5xx`, the server retries safe requests up to five times, waiting 500 ms, 1 s, 2 s, 4 s and 4 s. It respects GitHub's rate-limit cooldowns and stops retrying within the request if the next wait would reach the deadline or exceed 4 s. Abiline checks for an existing reply or PR before posting again. After an uncertain [auto-merge](tasks.md#auto-merge) request, it checks the PR and merge queue without re-enabling auto-merge. This preserves a maintainer's cancellation.

If someone pushes to the PR branch while Abiline is working, OpenCode can [reconcile the changes](tasks.md#if-someone-pushes-to-the-same-branch) once before publication. Abiline never force-pushes. If the reply reports a saved commit and suggests `@abi continue`, post that as your next work comment. To retry a specific saved commit, use the exact ref from the reply, for example:

> @abi Review refs/abiline/unpublished/exec_... against the latest branch. Reapply the changes that are still needed and run the tests.

The ref lives in the task workspace. If the reply asks for manual reconciliation or a branch ownership check, ask the server operator to [inspect the saved work](server-installation.md#recover-a-rejected-commit) before retrying.

`init` saves the submission payload and `submit` retries once if the receipt is uncertain. Replay the same payload with `abi-cli submit --state ...` while the confirmed state file is available. The examples delete it when the job ends. For longer retention, keep it private on the runner, outside artifacts and logs.

If `init` lost its receipt or the queue filled before `submit`, rerun the original workflow once capacity is available. The same verified event can resume its open reservation with the saved task settings. Other events must wait for the first submission. For interrupted setup, follow [server recovery](server-installation.md#recovery).
