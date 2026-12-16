# GitHub workflows

Follow [client installation](client-installation.md) to set up the runner, secrets and Actions variables. Install [abiline.yml](workflows/abiline.yml) and [abiline-review.yml](workflows/abiline-review.yml) as separate files. They dispatch requests without checking out the PR.

Start a new issue comment, PR comment or formal review body with `@abi` followed by whitespace and a request:

> @abi Add pagination to the users endpoint.

To follow up, post a new command on the issue or its linked PR. For example, submit a review with inline comments and the review body `@abi Address my inline comments and run the API tests.`

## Supported events

The standard workflows handle all the events below. The per-event examples are for custom installations.

| Standalone example | GitHub event | Behavior |
|---|---|---|
| [issue-comment.yml](workflows/issue-comment.yml) | `issue_comment.created` on an issue | Starts or continues an issue task. |
| [pr-comment.yml](workflows/pr-comment.yml) | `issue_comment.created` on a PR | Continues the linked task or starts one on a writable branch in the same repository. |
| [pr-review.yml](workflows/pr-review.yml) + [pr-review-dispatch.yml](workflows/pr-review-dispatch.yml) | `pull_request_review.submitted` then `workflow_run.completed` | Accepts `COMMENTED` and current `CHANGES_REQUESTED` reviews of the current head. Dismissed and superseded reviews cannot trigger an update. |
| [issue-closed.yml](workflows/issue-closed.yml) | `issues.closed` | Finalizes the task without a mention. |
| [pr-closed.yml](workflows/pr-closed.yml) | `pull_request_target.closed` | Finalizes the task on closure or merge without a mention. |

Opening or assigning an issue or PR, editing a comment, posting an inline comment alone or approving a PR does not start work. Fork PRs are unsupported.

See [why a PR review takes two runs](client-installation.md#why-a-pr-review-takes-two-runs) for the handoff between the GitHub-hosted and trusted runners.

## Use a separate code repository

If issues and code live in different repositories, configure the `abi` environment, runner access and variables in both. Use the [standalone examples](#supported-events) instead of the standard pair: install `issue-comment.yml` and `issue-closed.yml` in the issue repository, and `pr-comment.yml`, `pr-review.yml`, `pr-review-dispatch.yml` and `pr-closed.yml` in the code repository.

To override `ABI_SOURCE_REPOSITORY`, put `repo: owner/repo` on its own unindented line in the issue comment that starts the task:

```text
@abi Add pagination to the users endpoint

repo: my-org/backend
```

The CLI removes the `repo:` line from the prompt. The server verifies the repository and base branch and saves them on the task. The result goes to the original issue and the draft PR goes to `my-org/backend`. The server token needs access to both repositories.

Invalid or repeated `repo:` lines block new tasks. Follow-ups always use the saved repository and base branch. PR comments and reviews use the PR's own repository and branch.

## Dispatch a command

`abi-cli` takes the text after `@abi` as the request. It collects the description, prior discussion and, for PRs, reviews, inline comments and changed file names. This context excludes the triggering body but includes its inline comments. The CLI strips HTML comments and elements with their contents, preserving Markdown code and autolinks. Use backticks or code blocks around code containing angle brackets.

When adapting the examples, keep these steps in the same job and use a private temporary directory for `ABI_WORKDIR`. Pass the protected `ABI_AGENT_API_KEY` secret to each `abi-cli` step, including finalization:

1. **Initialize.** `abi-cli init --bot abi --state "$ABI_WORKDIR/state.json"` reads [the event name and payload](https://docs.github.com/en/actions/reference/workflows-and-actions/variables#default-environment-variables) (`GITHUB_EVENT_NAME`, `GITHUB_EVENT_PATH`) and uses `ABI_GH_TOKEN` to collect context. For a forwarded review, also pass `--review-number` and `--review-id`. On `POST /tasks/init` success, the CLI saves its state and writes `task_id` and `setup_required` to `GITHUB_OUTPUT`. Skipped events leave both outputs unset.
2. **Set up once.** Provision resources only when `steps.abi.outputs.setup_required == 'true'`. Use the stable `task_id` to name them.
3. **Submit.** If `steps.abi.outputs.task_id` is present and earlier steps succeeded, run `abi-cli submit --state "$ABI_WORKDIR/state.json"` with any [setup files](#optional-setup-and-cleanup). `POST /tasks` returns `202` once queued. Commands are limited to 8 KiB, context to 32 KiB and the full submission to 256 KiB.

On closure, run only `abi-cli finalize`. It sends `POST /tasks/finalize` and expects `202` for tracked tasks, including duplicate closures, or `204` for untracked targets. It also accepts `pull_request.closed` from a trusted caller.

For custom API clients, the event ID is the GitHub comment or review ID as a decimal string. Reviews also require the reviewed commit as `head_sha`. On `POST /tasks/init`, the CLI sends `new_issue_source` for issue tasks so follow-ups ignore source overrides. Its `base_branch` defaults to the repository default. Explicit `source` requires a base branch and must match any saved mapping.

`POST /tasks/init` also accepts an optional `submodules` boolean for new issue and PR tasks. It defaults to `false`. See [Git submodules](client-installation.md#git-submodules).

On `POST /tasks`, the optional `project_instruction` string goes before the GitHub context for that execution. See [project instructions](client-installation.md#project-instructions).

## Optional setup and cleanup

On the first submission, `abi-cli submit` accepts two optional files:

- `--env-file setup.json`: a JSON object of strings, for example `{"DB_NAME":"abi_task_example"}`. OpenCode, hooks and cleanup receive these variables for the lifetime of the task. Values are protected from publication by default. See [non-secret CI settings](server-installation.md#non-secret-ci-settings).
- `--cleanup-file cleanup.sh`: text passed on stdin to [`cleanup.command`](abiline.yaml) after closure or inactivity, with the saved environment. The example `/bin/sh -s` command expects a self-contained, idempotent shell script. A dedicated cleanup program can instead accept a receipt, such as a task ID and nonce, validate it against the provisioned resources and use credentials stored only in its jail. The command is server-wide: every pending and new cleanup file must match its input format. Configure it **before** provisioning resources. Without it, the server rejects submissions containing a cleanup file with `400`.

The standard workflows need no provisioning scripts. The [standalone issue example](workflows/issue-comment.yml) shows the full sequence for creating one PostgreSQL database per task and dropping it when the task ends:

1. Install [setup.sh](workflows/examples/setup.sh) as `/opt/abi/setup.sh` (executable) and [cleanup.sh](workflows/examples/cleanup.sh) as `/opt/abi/cleanup.sh` (readable) on the trusted runner.
2. Make `createdb` available to the runner and `dropdb` available in the server's cleanup jail. Configure both to reach the same database server with the necessary permissions. The runner sends the script text and `DB_NAME`, not its own PostgreSQL connection settings.
3. If using the standalone example, set `ABI_PROVISION` to `true` in the issue repository. Setting it alone has no effect on the standard workflows.

Check the cleanup identity with `as_abiline jai -C default -mstrict -j abiline-cleanup -D sh -ec 'id; command -v dropdb'` using the [installation helper](server-installation.md#2-install-opencode-inside-jai). With local peer authentication PostgreSQL sees the shared `jai` UID, even though `$USER` says `abiline`. Use a separate database login for cleanup with access to the task databases. Set connection defaults in the cleanup home or pass non-secret settings after `-D` in `cleanup.command`, for example `-D, /usr/bin/env, PGHOST=db.example.org, PGUSER=abi_cleanup, /bin/sh, -s`. The role must be able to drop databases created by setup.

### Add setup to all request types

To adapt [abiline.yml](workflows/abiline.yml), keep `init`, setup and `submit` in the same job. Only the first reservation gets `setup_required: true`, and a task can start from an issue, a PR comment or a review.

1. Copy the `Provision example database` step from [issue-comment.yml](workflows/issue-comment.yml) after `Initialize issue task`. Give the whole step the YAML anchor `&provision`, just like `&submit`. Add `- *provision` before `- *submit` in both `pr-comment` and `pr-review`.
2. Replace the contents of `&submit` and `&cleanup` with the example's `Submit task` and `Remove local request files` steps, keeping the anchors. This passes the setup files only after successful provisioning and removes `setup.json` along with the private state.
3. Set `ABI_PROVISION` to `true` in the repository after installing the scripts. The `&cleanup` step only removes local files. The server runs the submitted cleanup script when the task ends.

## Share a workflow across an organization

For private repositories in one organization, keep [abiline-review.yml](workflows/abiline-review.yml) in each repository and share the dispatch jobs through a [reusable workflow](https://docs.github.com/en/actions/how-tos/reuse-automations/reuse-workflows). Each repository still owns its event triggers, variables and protected `abi` environment.

**In the shared repository**, for example `acme/automation`, [allow organization access](https://docs.github.com/en/actions/how-tos/reuse-automations/share-with-your-organization) under **Settings > Actions > General > Access**. Copy [abiline.yml](workflows/abiline.yml) to `.github/workflows/abiline.yml`. Replace its entire `on` block with:

```yaml
on:
  workflow_call:
    secrets:
      ABI_AGENT_API_KEY:
        required: true
```

Keep the job permissions and `environment: abi` on the trusted jobs. Give each calling repository access to the [self-hosted runner](https://docs.github.com/en/actions/reference/workflows-and-actions/reusing-workflow-configurations#how-reusable-workflows-use-runners) labeled `abi`.

**In each calling repository**, keep the original `on` and `permissions: {}` from `abiline.yml`. Replace its entire `jobs` block with the following, substituting your repository and a reviewed full commit SHA for `acme/automation` and `v1`:

```yaml
jobs:
  abiline:
    permissions:
      actions: read
      issues: read
      pull-requests: read
    uses: acme/automation/.github/workflows/abiline.yml@v1
    secrets:
      ABI_AGENT_API_KEY: ${{ secrets.ABI_AGENT_API_KEY }}
```

GitHub preserves the original event and caller repository. The called jobs can narrow the caller's permissions but cannot expand them. [Pass the environment secret by name](https://docs.github.com/en/actions/how-tos/reuse-automations/reuse-workflows#using-inputs-and-secrets-in-a-reusable-workflow) even though its value lives only in the caller's `abi` environment. The calling job cannot set `environment` or insert steps between `init` and `submit`.

### Different setup for two repositories

Keep the callers identical. In the shared workflow, [add the setup steps](#add-setup-to-all-request-types) and replace the `ABI_PROVISION` condition on `&provision` with a check for the two callers:

```yaml
if: >-
  steps.abi.outputs.setup_required == 'true' &&
  (github.repository == 'acme/api' || github.repository == 'acme/web')
```

Install trusted `setup.sh` and `cleanup.sh` pairs under `/opt/abi/acme/api/` and `/opt/abi/acme/web/` on each eligible runner. In `&provision`, invoke `"/opt/abi/$GITHUB_REPOSITORY/setup.sh" "$ABI_TASK_ID" > "$ABI_WORKDIR/setup.json"`. In the successful provisioning branch of `&submit`, use `--cleanup-file "/opt/abi/$GITHUB_REPOSITORY/cleanup.sh"`. Other repositories submit without either file. This selects scripts by the repository receiving the event, even if `ABI_SOURCE_REPOSITORY` points elsewhere.

## Logs and recovery

Match the request, task and execution IDs in the Actions log to the server journal. Check the HTTP status: `400` invalid input, `401` invalid key, `403` denied author, `404` unknown target or event, `409` conflicting task or submission.

`submit` saves the payload before sending it and retries once if the receipt is uncertain. While the state file is available, repeat `abi-cli submit --state ...` to replay the same payload without refreshing context or rerunning setup. The examples delete local files when the job ends. If you need longer retention, store them privately on the runner, outside artifacts and logs.

If `init` lost its receipt or setup was interrupted, follow [server recovery](server-installation.md#recovery). Rerunning `init` does not grant setup a second time.
