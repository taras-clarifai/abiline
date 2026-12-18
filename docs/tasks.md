# Task commands

Use these commands on [GitHub](github.md) or [GitLab](gitlab.md). Put project instructions, build commands and test requirements in [`AGENTS.md`](https://opencode.ai/docs/rules) at the root of the code repository.

## Start a task

Start a new comment on an open issue with `@abi`, a space and your request:

> @abi Add pagination to the users endpoint and test the last page.

Abiline tries to react with `:eyes:` when it verifies your request. If it takes no action, it replies in the original thread explaining why, even if the reaction succeeded. For example, if you ask to stop an idle task, the reply says there is no active OpenCode run to stop. GitLab also supports a `:zzz:` reaction. GitHub shows `:zzz:` in the reply. A status reply counts as an action.

Abiline retries failed acknowledgments after temporary provider errors without rerunning the command. If a previously rejected request succeeds on retry, Abiline corrects the reply and tries to remove the sleeping reaction. If `abi-cli` cannot reach the server to report a failure, check the CI job log.

<!-- coderabbit-ai-generated:v1 -->

<!-- coderabbit-ai-generated-section:v1:7a0e62559932a25e1925f3d8a9c72df47dba5b2e6c27ae433499e997994e6e93 -->

On GitHub, you can start work when you open an issue by putting `@abi task-start` on a line by itself in the description:

```text
Add pagination to the users endpoint and test the last page.

@abi task-start
```

Use exactly one trigger line, outside quotes, code blocks and HTML comments. Abiline uses the rest of the description as the request, or the title if there is no other text. On GitLab, put your request in a new comment on the issue. Editing an issue or comment does not start work.

<!-- /coderabbit-ai-generated:v1 -->

Keep requests within 8 KiB. Put code containing angle brackets in backticks or fenced code blocks so it isn't stripped as HTML.

## Choose a repository, task tag or effort level

Add any of these lines to the issue description or comment that starts the task. Use each at most once, without indentation.

| Example | When to use it |
|---|---|
| `abi-repo: my-org/backend` | Work in another repository on the same provider. Use the full path, including any subgroups. |
| `abi-tag: postgres` | Run a [setup or cleanup command](server-installation.md#task-tags) configured by the server operator. |
| `abi-effort: hard` | Choose an [effort level](server-installation.md#effort-levels): `easy` (alias: `low`), `default` (aliases: `medium`, `normal`) or `hard` (aliases: `high`, `xhigh`). Omit for `default`. |

These settings stay with the task through follow-ups and restarts. In work requests on a PR or MR, the lines count as ordinary text.

## Review and follow up

Post a new comment on the issue or its linked PR or MR to continue with the same conversation, workspace and branch:

> @abi Keep the existing response format and add a test for an empty result.

You can also start on an existing PR or MR. Use a writable, unprotected branch in the same repository, other than the default branch. For inline feedback, see [GitHub reviews](github.md#request-changes-in-a-review) or [GitLab discussions](gitlab.md#try-it).

## Control a task

Post a command as a new comment, outside quotes and code blocks. A tab or four leading spaces mark a code example. Blank lines and standalone `abi-repo:`, `abi-tag:` and `abi-effort:` lines are ignored for task controls. They do not change the task settings. Other text turns `task-status`, `task-stop` or `task-finish` into a work request.

| Command | Result |
|---|---|
| `@abi task-status` | Show the task ID, state, elapsed time and whether OpenCode is running. |
| `@abi task-stop` | Stop the active OpenCode run. Keep queued requests. `task-cancel` and `task-abort` also work. |
| `@abi task-restart` | Queue the current request again with its original context. If the task is idle, repeat the latest request. |
| `@abi task-restart Use cursor pagination instead.` | Queue the new instructions as the next request, even if the previous run has finished. |
| `@abi task-finish` | End the task permanently, cancel queued work and run cleanup. Leave the issue, PR or MR and remote branch in place. |

Both `task-stop` and `task-restart` stop OpenCode if it is running. They cannot interrupt setup, hooks or publication. Restarts join the end of the queue on the same open task. If a newer run starts before the restart is processed, post a fresh command.

Tasks also end when you close the issue, close or merge the PR or MR, or reach the idle timeout (48 hours by default). Check `task-status` for `finalized`. Start a new issue for more work.
