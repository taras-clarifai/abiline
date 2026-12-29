# Task commands

Use these commands on [GitHub](github.md) or [GitLab](gitlab.md). Put project instructions, build commands and test requirements in [`AGENTS.md`](https://opencode.ai/docs/rules) at the root of the code repository.

## Start a task

Start a new comment on an open issue with `@abi`, a space and your request:

> @abi Add pagination to the users endpoint and test the last page.

Abiline tries to react with `:eyes:` when it verifies your request. If it takes no action, it replies in the original thread explaining why, even if the reaction succeeded. For example, if you ask to stop an idle task, the reply says there is no active OpenCode run to stop. GitLab also supports a `:zzz:` reaction. GitHub shows `:zzz:` in the reply. A status reply counts as an action.

Abiline retries failed acknowledgments and status replies after temporary provider errors without rerunning the command. A delayed status reply shows the snapshot from when you requested it. Post `@abi task-status` again for a fresh snapshot. If a previously rejected request succeeds on retry, Abiline corrects the reply and tries to remove the sleeping reaction. If `abi-cli` cannot reach the server to report a failure, check the CI job log.

To start work when you open an issue, put `@abi task-start` on a line by itself in the description:

```text
Add pagination to the users endpoint and test the last page.

@abi task-start
```

Use exactly one trigger line, outside quotes, code blocks and HTML comments. Abiline uses the rest of the description as the request, or the title if there is no other text. Editing an issue or comment does not start work.

Keep requests within 8 KiB. Put code containing angle brackets in backticks or fenced code blocks so it isn't stripped as HTML.

## Recurring issues

Put the prompt in the description of an existing issue, with `abi-keep-open: true` on its own unindented line:

```text
Check README.md for broken relative links. Fix them and verify the new targets.

abi-keep-open: true
abi-effort: easy
```

Schedule `abi-cli run --issue 42` using the [GitHub Actions](github.md#schedule-a-recurring-issue) or [GitLab CI](gitlab.md#schedule-a-recurring-issue) example. Replace `42` with your issue number. The directive alone does not start work. Each scheduled run starts a fresh OpenCode conversation using the current description, without comments or previous reports. Editing the description changes the next request. The task keeps its repository, tag and effort settings.

The server checks the issue author and the last reported editor of the exact description against its allowed users. When an allowed user starts a task by comment, Abiline ignores `abi-keep-open` in a description written or edited by someone outside the allowlist. A runner with `ABI_AGENT_API_KEY` can request a run of any eligible issue. The CI run ID prevents duplicate submissions; it does not restrict when a runner can submit.

Abiline posts the result on the issue even when nothing changes. It saves the keep-open setting when it creates a task or accepts a scheduled run on an existing task. New PRs and MRs use `Related to #42` or `Related to owner/tracker#42` in the description. Closing or merging the PR or MR allows cleanup and a fresh branch from the current base on the next run.

If a draft already exists when you add the directive, remove its `Closes` line manually before merging. On GitLab, also change a title like `Implement #42` to `Work on #42`. GitLab recognizes `Implement` as a [closing keyword](https://docs.gitlab.com/user/project/issues/managing_issues/#default-closing-pattern).

The CI job ends at submission. `POST /tasks/run -> 202` returns the execution receipt, including on retries of an accepted run. A closed issue, busy task or open linked PR or MR skips the run (`204`). Close the issue to pause the schedule, or disable the schedule in CI.

If the linked PR or MR reopens while the run is queued, or the workspace has unpublished edits or commits, Abiline skips the run and explains why on the issue. [Finish the previous work](#continue-unfinished-work) or ask the server operator to set it aside before retrying.

### Auto-merge

By default, scheduled runs open drafts. To let [GitHub](github.md#schedule-a-recurring-issue) or [GitLab](gitlab.md#schedule-a-recurring-issue) merge changes after required checks and approvals pass, add `--auto-merge` to the trusted CI job:

```sh
abi-cli run --issue 42 --auto-merge
```

Keep `abi-keep-open: true` in the issue. Only the CI request can opt in. Anyone with `ABI_AGENT_API_KEY` can request auto-merge for any eligible issue. Restrict runner access and the server's allowed users to people you trust to choose the prompt and code repository. Require CI checks on the target branch and avoid granting the server account permission to bypass them.

If there are changes, Abiline opens a ready PR or MR targeting the task's base branch and requests auto-merge for the published commit SHA. Check the issue for confirmation and the linked PR or MR for the final outcome. While it stays open, later scheduled runs skip the issue.

Abiline checks the head commit and both branches before requesting auto-merge and verifies the provider's response. A changed head stops activation and leaves the link available for review. Both APIs accept an expected head SHA, but neither can lock the target branch during the request. Avoid retargeting the PR or MR. Give the server account merge access only on intended branches.

If Abiline loses the response or restarts during activation, it checks the provider's status without sending the merge request again. Only an explicit temporary rejection allows another attempt. If Abiline cannot confirm activation, it reports a failure on the issue. Check the linked PR or MR before taking further action: the provider may still merge it.

The flag applies to one run. A retry with the same CI run ID and a different setting returns `409`. Abiline also rejects auto-merge if an earlier run pushed a branch without a linked PR or MR. Finish that work without the flag first.

Follow-ups and restarts do not request auto-merge. Abiline blocks pushes while the provider reports active auto-merge or GitHub merge queue membership. This also applies to `abi-merge: true` and `abiline publish`. Disable auto-merge or remove the PR from the queue before requesting changes. If a push was blocked, [continue the preserved work](#continue-unfinished-work). Closing the issue or disabling the schedule only stops future runs.

## Choose a repository, task tag or effort level

Add any of these lines to the issue description or comment that starts the task. Use each at most once, without indentation.

| Example | When to use it |
|---|---|
| `abi-repo: my-org/backend` | Work in another repository on the same provider. Use the full path, including any subgroups. |
| `abi-tag: postgres` | Run a [setup or cleanup command](server-installation.md#task-tags) configured by the server operator. |
| `abi-effort: hard` | Choose an [effort level](server-installation.md#effort-levels): `easy` (alias: `low`), `default` (aliases: `medium`, `normal`) or `hard` (aliases: `high`, `xhigh`). Omit for `default`. |

Follow-ups and restarts keep these settings. You can [switch repositories on an issue restart](#switch-repositories). In work requests on a PR or MR, the lines count as ordinary text.

If you write `repo:`, `tag:` or `effort:` with a valid value but forget the `abi-` prefix, Abiline suggests the correct spelling in an issue comment. The unprefixed line stays part of the request and does not change the task settings.

## Review and follow up

Post a new comment on the issue or its linked PR or MR to continue with the same conversation, workspace and branch:

> @abi Keep the existing response format and add a test for an empty result.

You can also start on an existing PR or MR. Use a writable, unprotected branch in the same repository, other than the default branch. For inline feedback, see [GitHub reviews](github.md#request-changes-in-a-review) or [GitLab discussions](gitlab.md#try-it).

### Continue unfinished work

If a run fails or publication is rejected, post a follow-up such as `@abi Continue from the existing edits and rerun the tests.` OpenCode can continue with staged, unstaged and untracked files and local commits based on the recorded checkout. Abiline provides the baseline commit, a summary of pending changes and the previous failure reason when available.

If the first push failed after the base branch advanced, post `@abi continue` on the issue. Abiline saves a [local checkpoint](server-installation.md#recovery) and gives OpenCode the verified base tip as `refs/abiline/incoming` alongside your unpublished work. OpenCode reconciles the changes and reruns relevant checks. Abiline verifies that the task branch includes that tip before publishing. If the base advances again and the push fails, send another follow-up. Abiline tracks which version of the base each branch includes across local merges and still scans each unpublished commit.

Abiline can check up to 64 merges between different earlier versions of the base or linked PR/MR branch per publication attempt. Merging the current tip does not count toward this limit. If publication stops at the limit, ask OpenCode to preserve the edits and simplify the unpublished history before retrying.

If Abiline reports unresolved Git conflicts, a risk to ignored files or a checkpoint size limit, ask the server operator to [prepare the workspace for another repair](server-installation.md#blocked-branch-repair) before retrying. An unresolved index prevents OpenCode from starting on a follow-up.

If publication was blocked, check whether the message refers to pending files or unpublished commits. A later commit that removes a file still sends its earlier contents. For a history problem, try `@abi Fix the publication error in the unpublished commits, preserve the other edits and rerun the tests.`

**A successful follow-up can publish all eligible changes, even if OpenCode makes no new edits.** That includes edits from [SSH sessions](server-installation.md#opencode-session) and existing empty commits, such as a commit to rerun CI. Set aside experiments before leaving the workspace.

### If someone pushes to the same branch

On an open PR or MR, Abiline can reconcile new commits with unpublished work. If the branch advanced before the run, OpenCode gets the new tip alongside the existing edits. If it advanced while OpenCode was working, Abiline can ask OpenCode for one extra turn in the same session, within the original timeout. OpenCode resolves conflicts and reruns relevant checks. Abiline verifies that the task branch includes the new tip before publishing.

When a merge includes the verified tip, Abiline compares the result with each parent that includes that tip. Files inherited unchanged from the remote branch do not count as local edits. Abiline still checks every outgoing commit, including changes reverted before publication.

Before repair, Abiline saves the local commits, staged and unstaged edits and non-ignored untracked files in a [local checkpoint](server-installation.md#recovery). The result comment includes its `refs/abiline/pre-repair/...` ref and commit ID. If the repair leaves the same file tree as the incoming tip, Abiline checks that the tip already contains the local versions of the changed files. If that check fails, include the checkpoint commit ID in a follow-up request and ask OpenCode to recover the missing edits.

If the check for a concurrent push runs out of time after OpenCode finishes, Abiline proceeds with the normal publication checks. A timeout during the repair turn itself still stops the run.

If the branch moves again or changes during publication, check the result comment. If Abiline left the saved commit checked out to protect ignored files, ask the server operator to [move those files outside the checkout](server-installation.md#blocked-branch-repair) first. To retry the saved commit, post `@abi continue` as your next work request. After a normal branch advance, Abiline gives OpenCode the verified saved commit to reapply where relevant. For a later retry or rewritten history, include the `refs/abiline/unpublished/...` ref from the reply.

On a linked PR or MR, automatic repair applies to ordinary work requests and restarts. GitHub reviews, `abi-merge: true` and manual publication keep their own checks. If unpublished work blocks synchronization after a history rewrite or a submodule pin change, ask the server operator to [save the work and restore the checkout](server-installation.md#recovery).

### Merge the base branch before a run

Put `abi-merge: true` on its own unindented line in an issue or PR/MR work request, a GitHub review or a restart:

```text
@abi Fix the review comments and run the tests.
abi-merge: true
```

```text
@abi task-restart
abi-merge: true
```

Abiline fetches the current base branch of the code repository and merges it into the published task branch. It pushes the merge before OpenCode starts. If the task branch is already up to date, Abiline skips the merge. A conflict stops the run without modifying the checkout. Resolve the conflict on the remote task branch and retry.

The directive applies only to this request. A plain `task-restart` repeats the instructions without requesting another merge. Omit the directive or use `abi-merge: false` to skip it.

The merge stays on the remote branch even if OpenCode fails or you stop the run. Abiline publishes any new edits separately after a successful run. Merging requires a clean checkout. If a run leaves unpublished work, continue without `abi-merge: true` first.

With submodules enabled, Abiline checks out the pins recorded by the parent repository and refreshes submodule remote-tracking branches before each run. The refresh leaves the pins unchanged. Ask OpenCode to [advance direct submodules and check out their nested pins](github.md#use-git-submodules) when needed.

On any run, Abiline can commit a changed pin for an existing clean submodule. Publish the referenced commit in the submodule repository first. Abiline checks that it can fetch the pin before publishing the parent repository. Keep `.gitmodules` changes separate from pin updates. Abiline does not push changes inside submodules.

### If the linked PR or MR is closed

To keep working on the same branch, reopen the linked PR or MR and its original issue before requesting more work. If Abiline can't find the PR or MR, check the server token's access.

If the PR or MR was merged or you want a new branch, leave it closed. Reopen the original issue if necessary. If the task is still active, post `@abi task-finish` first. Your next work request on the issue starts from the current base branch. Abiline opens a new draft if there are changes.

If the PR or MR closes after Abiline prepares a commit but before it pushes, Abiline saves the commit in the task workspace until cleanup. To reapply it, reopen the PR or MR before cleanup and include the `refs/abiline/unpublished/...` reference from the result in a new work comment.

## Control a task

Post a command as a new comment, outside quotes and code blocks. A tab or four leading spaces mark a code example. Task controls ignore blank lines and standalone `abi-tag:` and `abi-effort:` lines. Only `task-restart` on an issue uses `abi-repo:`. Other text turns `task-status`, `task-stop` or `task-finish` into a work request.

| Command | Result |
|---|---|
| `@abi task-status` | Show the task ID, state, elapsed time and whether OpenCode is running. |
| `@abi task-stop` | Stop the active OpenCode run. Keep queued requests. `task-cancel` and `task-abort` also work. |
| `@abi task-restart` | Queue the current request again with its original context. If the task is idle, repeat the latest request. |
| `@abi task-restart Use cursor pagination instead.` | Queue the new instructions as the next request, even if the previous run has finished. |
| `@abi task-finish` | Stop OpenCode, cancel queued work and clean up local resources. Leave the issue, PR or MR and remote branch in place. |

Both `task-stop` and `task-restart` stop OpenCode if it is running. They cannot interrupt setup, hooks or publication. Restarts join the end of the queue on the same open task. If a newer run starts before the restart is processed, post a fresh command.

When you interrupt a run, Abiline saves local commits and stashes outstanding edits before starting the next request. If that fails, queued requests and manual publication cannot use the interrupted work. Ask the server operator to [restore a clean checkout](server-installation.md#recovery) before retrying.

### Switch repositories

If work started in the issue tracker by mistake, post a new comment on the original issue:

```text
@abi task-restart
abi-repo: my-org/backend
```

This repeats the request in the selected repository. To replace the instructions, add them after `task-restart`. If the repository changes, Abiline cleans up the old workspace, including unpublished changes, and starts a fresh OpenCode session and branch from the new repository's default branch. The old remote branch and any PR or MR stay in place, but the task no longer links to them. Follow-ups on the issue use the new repository.

Switching repositories keeps the task tag, effort level and submodule setting. If the tag is not allowed in the new repository, Abiline rejects the restart before stopping the current run.

## Cleanup and resuming work

Abiline cleans up after the idle timeout (48 hours by default) or when the thread where the task started closes:

- **Started on an issue:** Closing the issue triggers cleanup. By default, Abiline adds `Closes #42` to the PR or MR description in the same repository or `Closes owner/tracker#42` across repositories. [GitHub](github.md#5-try-it) or [GitLab](gitlab.md#the-issue-stays-open-after-merge) can then close the issue when you merge into the code repository's default branch. For [keep-open tasks](#recurring-issues), closing the linked PR or MR schedules cleanup after active and queued work finishes.
- **Started on a PR or MR:** Closing or merging that PR or MR triggers cleanup.

`finalized` in `task-status` means cleanup is complete. Cleanup removes the local checkout, unpublished changes, saved Git refs and task jails. The task ID, settings and request history stay on the server.

To resume, post a new `@abi` request or `@abi task-restart` on the open thread. Reopening alone does not run anything. Requests sent during `finalizing` wait in the queue until cleanup succeeds. The next run creates a fresh workspace and OpenCode conversation, using the current head of the linked branch if the PR or MR is open.
