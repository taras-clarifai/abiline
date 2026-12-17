# Architecture

A **task** belongs to an issue or pull request. Each accepted work request adds one **execution** to that task. An issue and the draft PR Abiline opens for it share the same task, so a review can continue the conversation that started on the issue.

```mermaid
flowchart TB
    GH["GitHub"]
    subgraph host["Linux host"]
        CI["Actions runner: abi-cli<br/>Separate OS account"]
        Server["Abiline controller: abiline.service"]
        State[("SQLite queue and task state")]
        Git["Controller Git: private repository"]
        subgraph jails["Separate jai homes"]
            Agent["OpenCode"]
            Local["Workspace Git"]
            Hooks["Hooks"]
            Tags["Tag setup and cleanup"]
        end
        Work["Task worktree"]
        CI -->|"HTTP over loopback"| Server
        Server --> State
        Server --> Git
        Server --> Agent
        Server --> Local
        Server --> Hooks
        Server --> Tags
        Agent --> Work
        Local --> Work
        Hooks --> Work
    end
    GH -->|"New issues, comments, reviews and closures"| CI
    Server -->|"Verify events and publish results"| GH
    Git <-->|"Fetch and push"| GH
    Agent -->|"Authenticated requests"| Provider["Model provider"]
```

## From request to queue

The [GitHub workflow](github-workflows.md) filters new issues, comments and reviews by author and mention. `abi-cli` collects the request and discussion context, then calls `POST /tasks/init`. The shared API key authenticates the client. The controller independently fetches the GitHub issue, comment or review to verify the target and author.

The controller checks the optional [task tag](server-installation.md#task-tags) against the resolved source repository. The first reservation records the tag and whether it requires setup and cleanup. The commands live only in server configuration. The workflow submits the request and context to `POST /tasks`. The controller encrypts sensitive fields and queues the execution in SQLite before returning `202 Accepted`. An identical retry returns the original execution ID.

## From queue to workspace

The scheduler runs up to `max_concurrent` executions, one at a time per task and branch. Controller Git fetches the base branch for a new issue or the existing head for a same-repository PR. Each task keeps its own branch, worktree and OpenCode session ID.

Before the first issue push, the worker checks that `agent/<task-id>` is free and fast-forwards a clean checkout if the base advanced. This updates the expected SHA and the controller's base for outgoing change checks, leaving the published SHA empty. After a confirmed push but before PR linkage, the worker checks branch ownership and write access and accepts only fast-forwards from the last confirmed head. A missing or replaced branch requires manual reconciliation.

When a PR branch changes between runs, the worker verifies the open PR, repository, branch names and push access, then fetches the exact head reported by GitHub. Controller Git sends the new objects to workspace Git on stdin. The worker updates a clean workspace and records both the expected and published head before continuing the same session. Local changes or unpublished commits block synchronization. Reviews still have to match the current head, and publication still checks for concurrent pushes.

Before checkout, controller Git pins the verified target in its private `refs/abiline/sync` ref. The worker clears the ref after recording the new state in SQLite. If interrupted, the next worker accepts only a clean checkout at the recorded or pinned commit, completes any outstanding state update and checks GitHub again. If a changed `.gitignore` exposes local files, move them out of the workspace before retrying.

Before the first workspace hook, the controller runs the tag's setup command outside the worktree and encrypts its environment output. Follow-ups reuse this environment.

For each execution, the controller starts `opencode run --standalone` in the worktree with the saved session ID. It sends the issue or PR prompt on stdin and reads the result as JSON events. OpenCode keeps the provider login and conversation history in its persistent home. Optional hooks run after worktree creation, before and after each run, and before publication.

[Session controls](github-workflows.md#control-a-task) use `POST /tasks/control` directly. Only the OpenCode run is cancellable. The controller stops its process group and verifies inactivity before releasing the task. Workspace Git preserves the interrupted HEAD under `refs/abiline/cancelled/<execution-id>` and stashes pending changes, including untracked files outside `.abiline/`. Enabled submodules keep their own stashes. Restoring the expected head can expose newly unignored files, which get a second stash. If the workspace cannot be restored and verified clean, Abiline preserves the work, cancels the queued replacement and reports that reconciliation is required.

## Publication and cleanup

Abiline automatically stages tracked edits, deletions and new files that Git does not ignore. Untracked files under `.abiline/` stay local. New files go through the same path, size and credential checks as tracked edits. If a file has both staged and unstaged changes, Abiline stops rather than overwrite the staged version.

Workspace Git packages the candidate commit in a Git bundle. The controller checks the outgoing changes and expected remote head, then pushes the validated commit from its private repository. Only the controller has the GitHub write token. The first published change for an issue opens a draft PR.

If the destination moves before publication, the controller keeps the validated candidate under `refs/abiline/candidates/<execution-id>`. A GitHub branch lookup returning 404 requires a separate Git check to confirm deletion. Before touching the workspace, the controller records the encrypted conflict reason and switches the execution to `reconciling` in one SQLite update. Recovery of that execution can only finish saving the work, even if the remote moves back. For a clean checkout at the exact candidate commit, workspace Git saves `refs/abiline/unpublished/<execution-id>` and restores the previous checkout. A dirty or unexpected checkout requires manual reconciliation. Abiline never force-pushes or automatically reapplies the saved commit.

The controller posts the result on the issue or PR that received the command. It retries comment and progress label delivery independently of OpenCode.

On closure, `abi-cli` calls `POST /tasks/finalize`. An authorized `@abi task-finish` uses `POST /tasks/control` to request the same finalization while leaving the issue and PR open. The controller records the command and cancels queued executions in one transaction before stopping any active OpenCode run.

Finalization by command, closure or inactivity (48 hours by default) blocks new work. The controller waits for active work to stop before running any required tag cleanup with the saved task environment. A missing or failing command leaves cleanup pending for retry. The controller clears the environment on finalization. In the [recommended jai configuration](server-installation.md#execution-commands), tag commands have no access to the worktree. The worktree and OpenCode session remain on disk.
