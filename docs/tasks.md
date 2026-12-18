# Task commands

Use these commands on [GitHub](github.md) or [GitLab](gitlab.md). Put project instructions, build commands and test requirements in [`AGENTS.md`](https://opencode.ai/docs/rules) at the root of the code repository.

## Start a task

Start a new comment on an open issue with `@abi`, a space and your request:

> @abi Add pagination to the users endpoint and test the last page.

To start work when you open an issue, put `@abi task-start` on a line by itself in the description:

```text
Add pagination to the users endpoint and test the last page.

@abi task-start
```

Use exactly one trigger line, outside quotes, code blocks and HTML comments. Abiline uses the rest of the description as the request, or the title if there is no other text. Editing an issue or comment does not start work.

Keep requests within 8 KiB. Put code containing angle brackets in backticks or fenced code blocks so it isn't stripped as HTML.

## Choose a repository, task tag or effort level

Add any of these lines to the issue description or comment that starts the task. Use each at most once, without indentation.

| Example | When to use it |
|---|---|
| `abi-repo: my-org/backend` | Work in another repository on the same provider. Use the full path, including any subgroups. |
| `abi-tag: postgres` | Run a [setup or cleanup command](server-installation.md#task-tags) configured by the server operator. |
| `abi-effort: hard` | Choose an [effort level](server-installation.md#effort-levels): `easy`, `default` or `hard`. Omit for `default`. `medium` is an alias for `default`. |

These settings stay with the task through follow-ups and restarts. On a PR or MR, the lines count as ordinary text.

## Review and follow up

Post a new comment on the issue or its linked PR or MR to continue with the same conversation, workspace and branch:

> @abi Keep the existing response format and add a test for an empty result.

You can also start on an existing PR or MR. Use a writable, unprotected branch in the same repository, other than the default branch. For inline feedback, see [GitHub reviews](github.md#request-changes-in-a-review) or [GitLab discussions](gitlab.md#try-it).

## Control a task

Post a command as a new comment. Use the entire comment for the command. Extra text turns `task-status`, `task-stop` or `task-finish` into a work request.

| Command | Result |
|---|---|
| `@abi task-status` | Show the task ID, state, elapsed time and whether OpenCode is running. |
| `@abi task-stop` | Stop the active OpenCode run. Keep queued requests. `task-cancel` and `task-abort` also work. |
| `@abi task-restart Use cursor pagination instead.` | Stop the active run and queue the replacement instructions. Include a new request. |
| `@abi task-finish` | End the task permanently, cancel queued work and run cleanup. Leave the issue, PR or MR and remote branch in place. |

Stop and restart apply only while OpenCode is running. They cannot interrupt setup, hooks or publication. If the task is idle, post a normal work request. If a restart arrived too late, post a fresh command.

Tasks also end when you close the issue, close or merge the PR or MR, or reach the idle timeout (48 hours by default). Check `task-status` for `finalized`. Start a new issue for more work.
