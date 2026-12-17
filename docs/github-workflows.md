# GitHub workflows

Follow [client installation](client-installation.md) to set up the runner, secrets and Actions variables. Install [abiline.yml](workflows/abiline.yml) and [abiline-review.yml](workflows/abiline-review.yml) as separate files. They dispatch requests without checking out the PR.

Start a new issue comment, PR comment or formal review body with `@abi` followed by whitespace and a request:

> @abi Add pagination to the users endpoint.

To follow up, post a new command on the issue or its linked PR. For example, submit a review with inline comments and the review body `@abi Address my inline comments and run the API tests.`

## Start a task when opening an issue

Put `@abi task-start` on a line by itself anywhere in the new issue description. For example:

```text
Add pagination to the users endpoint and test the last page.

@abi task-start
abi-repo: my-org/backend
abi-tag: postgres
abi-effort: hard
```

The CLI uses the description as the request after removing the trigger and optional `abi-repo:`, `abi-tag:` and `abi-effort:` lines. If no request text remains, it uses the issue title. Include exactly one trigger line. Matching ignores case and surrounding whitespace. Quotes, code examples, hidden HTML and lines with extra text do not trigger work.

Only opening the issue triggers this command. To start work on an existing issue, post a new `@abi` comment. Update the server, `abi-cli` and the issue workflow together. If you customize the mention, match `--bot` to the server's `control_bot` and update the workflow filter.

## Control a task

Task controls require the `task-` prefix. Unprefixed mentions such as `@abi finish` are ordinary work requests.

Post `@abi task-status` on the issue or PR to see the task ID, lifecycle, age, active or most recent execution, elapsed time since submission and whether OpenCode is running. The reply includes `Effort: default` only if you omitted [the effort level](#choose-an-effort-level). The reply goes to the thread where you asked. An untracked thread gets a no-task reply.

Post `@abi task-stop` (also `@abi task-cancel` or `@abi task-abort`) to cancel the current OpenCode run. This leaves the task open and any queued follow-ups in place.

To replace the current request, include the new instructions after `task-restart`:

> @abi task-restart Use cursor pagination instead. Test the last page.

Abiline queues the text after `task-restart` with the same discussion context and task settings as a normal request. It saves interrupted work locally and checks the latest branch before running the replacement in the same session. A bare `@abi task-restart` is skipped.

Stop and restart only apply while OpenCode is running. They cannot interrupt setup, hooks, Git publication or PR creation. Abiline ignores replays and events posted before the current run started, comparing timestamps to the second. If a delayed restart arrives during a newer run, Abiline explains why it left that run alone. Post a fresh `@abi task-restart` with instructions to replace it. For an idle, open task, post an ordinary `@abi` work comment.

Post `@abi task-finish` on the issue or PR to end the entire task without closing either on GitHub. This works even when OpenCode is idle. Abiline stops any active OpenCode run, cancels queued requests and rejects further work on the task. The remote branch stays in place. Finish is permanent for the issue and its linked PR. Start a new issue for further work.

Finish uses the same [cleanup process](architecture.md#publication-and-cleanup) as closure. Cleanup waits for active operations to settle, runs any required tag cleanup and clears the saved environment. Check `@abi task-status` for `finalizing` or `finalized`. Closing the issue or PR later does not repeat completed cleanup.

The usual author and event checks apply. Except for `task-restart`, the mention and command must be the entire original comment or review body, ignoring case and surrounding whitespace. Extra text, HTML or directives make it ordinary work, for example `@abi task-finish <xyz>` or `@abi task-stop retrying failed downloads`. Control requests and status replies are excluded from future discussion context. Abiline acknowledges controls with an eyes reaction. Failures to react or post feedback are logged independently of task execution and publication.

`abi-cli init` sends `POST /tasks/control` with `target`, `event` and the normalized `command` (`status`, `stop`, `restart` or `finish`) and expects `204`. Restart also sends `message` and `context`. The server fetches the GitHub body and checks the mention, command and replacement instructions. If you change `--bot`, set `control_bot` in the server configuration to the same name without `@` (default: `abi`). The CLI leaves `task_id` unset, so the existing workflow skips `submit`. Update both the server and CLI to use these commands.

## Supported events

The standard workflows handle all the events below. The per-event examples are for custom installations.

| Standalone example | GitHub event | Behavior |
|---|---|---|
| [issue-comment.yml](workflows/issue-comment.yml) | `issues.opened` | Starts a task for an allowed issue author with a standalone `@abi task-start` line. |
| [issue-comment.yml](workflows/issue-comment.yml) | `issue_comment.created` on an issue | Starts or continues an issue task. |
| [pr-comment.yml](workflows/pr-comment.yml) | `issue_comment.created` on a PR | Continues the linked task or starts one on a writable branch in the same repository. |
| [pr-review.yml](workflows/pr-review.yml) + [pr-review-dispatch.yml](workflows/pr-review-dispatch.yml) | `pull_request_review.submitted` then `workflow_run.completed` | Accepts `COMMENTED` and current `CHANGES_REQUESTED` reviews of the current head. Dismissed and superseded reviews cannot trigger an update. |
| [issue-closed.yml](workflows/issue-closed.yml) | `issues.closed` | Finalizes the task without a mention. |
| [pr-closed.yml](workflows/pr-closed.yml) | `pull_request_target.closed` | Finalizes the task on closure or merge without a mention. |

Editing or reopening an issue, opening a PR, assigning an issue or PR, editing a comment, posting an inline comment alone or approving a PR does not start work. Fork PRs are unsupported.

See [why a PR review takes two runs](client-installation.md#why-a-pr-review-takes-two-runs) for the handoff between the GitHub-hosted and trusted runners.

## Use a separate code repository

If issues and code live in different repositories, configure the `abi` environment, runner access and variables in both. Use the [standalone examples](#supported-events) instead of the standard pair: install `issue-comment.yml` and `issue-closed.yml` in the issue repository, and `pr-comment.yml`, `pr-review.yml`, `pr-review-dispatch.yml` and `pr-closed.yml` in the code repository.

To override `ABI_SOURCE_REPOSITORY`, put `abi-repo: owner/repo` on its own unindented line in the issue description or comment that starts the task:

```text
@abi Add pagination to the users endpoint

abi-repo: my-org/backend
```

The CLI removes the `abi-repo:` line from the prompt. The server verifies the repository and base branch and saves them on the task. The result goes to the original issue and the draft PR goes to `my-org/backend`. The server token needs access to both repositories.

In this example, commit `AGENTS.md` to the root of `my-org/backend`. OpenCode reads the same [project instructions](client-installation.md#project-instructions) for issue requests and PR follow-ups.

Invalid or repeated `abi-repo:` lines block new tasks. Follow-ups use the saved repository and base branch. PR comments and reviews use the PR's own repository and branch. To request server setup or cleanup, add an [`abi-tag:` line](#server-managed-task-tags).

## Choose an effort level

Put `abi-effort:` on its own unindented line in the issue description or comment that starts the task. Choose `easy`, `default` or `hard` to select the [model and reasoning level configured on the server](server-installation.md#effort-levels). Omit the line to use `default`. Existing `medium` directives are treated as `default`.

```text
@abi Find the cause of the intermittent test failure and fix it.
abi-effort: hard
```

The CLI removes the directive from the request. Empty, unknown or repeated levels block new tasks. Follow-ups and restarts reuse the original level, including on the linked PR. PR comments and reviews treat `abi-effort:` as ordinary text.

Custom clients can send `"effort":"hard"` on `POST /tasks/init`. Omit `effort` for the default. The API also accepts `medium` as an alias for `default`. Invalid, repeated or null values return `400`.

## Dispatch a command

For comments and reviews, `abi-cli` takes the text after `@abi` as the request. It collects the description, prior discussion and, for PRs, reviews, inline comments and changed file names. This context excludes the triggering body but includes its inline comments. The CLI omits standalone task command lines, including any `@abi task-start` markers left in the description, and keeps surrounding prose and Markdown examples. It strips HTML comments and elements with their contents, preserving Markdown code and autolinks. Use backticks or code blocks around code containing angle brackets.

When adapting the examples, keep these steps in the same job and use a private temporary directory for `ABI_WORKDIR`. Pass the protected `ABI_AGENT_API_KEY` secret to each `abi-cli` step, including finalization:

1. **Initialize.** `abi-cli init --bot abi --state "$ABI_WORKDIR/state.json"` reads [the event name and payload](https://docs.github.com/en/actions/reference/workflows-and-actions/variables#default-environment-variables) (`GITHUB_EVENT_NAME`, `GITHUB_EVENT_PATH`) and uses `ABI_GH_TOKEN` to collect context. For a forwarded review, also pass `--review-number` and `--review-id`. On `POST /tasks/init` success, the CLI saves its state and writes `task_id` and, for tagged tasks, `task_tag` to `GITHUB_OUTPUT`. Skipped events leave all outputs unset.
2. **Submit.** If `steps.abi.outputs.task_id` is present and earlier steps succeeded, run `abi-cli submit --state "$ABI_WORKDIR/state.json"`. `POST /tasks` returns `202` once queued. Commands are limited to 8 KiB, context to 32 KiB and the full submission to 256 KiB.

On closure, run only `abi-cli finalize`. It sends `POST /tasks/finalize` and expects `202` for tracked tasks, including duplicate closures, or `204` for untracked targets. It also accepts `pull_request.closed` from a trusted caller.

For custom API clients, the event ID is the GitHub issue, comment or review ID as a decimal string. For `issues.opened`, use event type `issue_opened` with `issue.id` as the event ID and `issue.number` as the target number. Reviews also require the reviewed commit as `head_sha`. On `POST /tasks/init`, the CLI sends `new_issue_source` for issue tasks so follow-ups ignore source overrides. Its `base_branch` defaults to the repository default. Explicit `source` requires a base branch and must match any saved mapping.

`POST /tasks/init` also accepts an optional `submodules` boolean for new issue and PR tasks. It defaults to `false`. See [Git submodules](client-installation.md#git-submodules).

## Server-managed task tags

A workflow can select one [server-configured tag](server-installation.md#task-tags). It cannot supply scripts or task variables. To override the default on a new issue task, put `abi-tag:` on its own unindented line, with or without `abi-repo:`:

```text
@abi Add pagination tests
abi-repo: my-org/backend
abi-tag: postgres
```

The CLI removes both directives from the agent prompt. Bare `repo:` and `tag:` lines are ordinary text. Quoted text, code examples and inline mentions of `abi-tag:` do not select a tag. Empty, malformed or repeated `abi-tag:` lines block new tasks. PR comments and reviews treat `abi-tag:` as ordinary text.

For new tasks, the CLI uses the first available setting: issue `abi-tag:`, `abi-cli init --tag`, then `ABI_TASK_TAG` from the calling repository's Actions variables. With none set, the task runs no tag commands. Follow-ups on the issue and its linked PR reuse the saved tag.

`POST /tasks/init` accepts `"tag":"postgres"`. Omit `tag` or use `""` for no tag. Unknown, repeated or null tags return `400`. A disallowed source repository returns `403`. The response contains `task_id`, `created` (true for a new reservation) and the saved `tag` for tagged tasks.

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

### Different setup for different callers

Set `ABI_TASK_TAG` in each calling repository or replace its entry under `env: &client` in the shared workflow:

```yaml
ABI_TASK_TAG: ${{ github.repository == 'acme/api' && 'postgres' || '' }}
```

This defaults to `postgres` only for the caller `acme/api`. An authorized issue author can change the source with `abi-repo:` or override the default tag with `abi-tag:`. To restrict PostgreSQL to the code in `acme/api`, set `repositories: [acme/api]` on the server's `postgres` tag.

## Logs and recovery

If the server rejects a request, `abi-cli` prints the reason in the Actions log alongside the HTTP status and request ID. Check the HTTP status: `400` invalid input, `401` invalid key, `403` denied author or tag, `404` unknown target or event, `409` conflicting task, stale review, protected branch or full queue. Once the server accepts a request, check the issue or PR for the execution result.

If someone pushes while Abiline is working, Abiline stops publication and reports the saved commit's local ref in the thread. It never force-pushes or merges the changes automatically. To retry, post a new work comment using the exact ref from the reply, for example:

> @abi Review refs/abiline/unpublished/exec_... against the latest branch. Reapply the changes that are still needed and run the tests.

The ref lives in the task workspace. If the reply asks for manual reconciliation or a branch ownership check, ask the server operator to [inspect the saved work](server-installation.md#recover-a-rejected-commit) before retrying.

`init` saves the submission payload and `submit` retries once if the receipt is uncertain. Replay the same payload with `abi-cli submit --state ...` while the confirmed state file is available. The examples delete it when the job ends. For longer retention, keep it private on the runner, outside artifacts and logs.

If `init` lost its receipt or the queue filled before `submit`, rerun the original workflow once capacity is available. The same verified event can resume its open reservation with the saved task settings. Other events must wait for the first submission. For interrupted setup, follow [server recovery](server-installation.md#recovery).
