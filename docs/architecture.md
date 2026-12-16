# Architecture

A **task** belongs to an issue or pull request. Each accepted `@abi` command adds one **execution** to that task. An issue and the draft PR Abiline opens for it share the same task, so a review can continue the conversation that started on the issue.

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
    GH -->|"Comments, reviews and closures"| CI
    Server -->|"Verify events and publish results"| GH
    Git <-->|"Fetch and push"| GH
    Agent -->|"Authenticated requests"| Provider["Model provider"]
```

## From comment to queue

The [GitHub workflow](github-workflows.md) filters comments and reviews by author and mention. `abi-cli` collects the request and discussion context, then calls `POST /tasks/init`. The shared API key authenticates the client. The controller independently fetches the GitHub comment or review to verify the target and author.

The controller checks the optional [task tag](server-installation.md#task-tags) against the resolved source repository. The first reservation records the tag and whether it requires setup and cleanup. The commands live only in server configuration. The workflow submits the request and context to `POST /tasks`. The controller encrypts sensitive fields and queues the execution in SQLite before returning `202 Accepted`. An identical retry returns the original execution ID.

## From queue to workspace

The scheduler runs up to `max_concurrent` executions, one at a time per task and branch. Controller Git fetches the base branch for a new issue or the existing head for a same-repository PR. Each task keeps its own branch, worktree and OpenCode session ID.

Before the first workspace hook, the controller runs the tag's setup command outside the worktree and encrypts its environment output. Follow-ups reuse this environment.

For each execution, the controller starts `opencode run --standalone` in the worktree with the saved session ID. It sends the issue or PR prompt on stdin and reads the result as JSON events. OpenCode keeps the provider login and conversation history in its persistent home. Optional hooks run after worktree creation, before and after each run, and before publication.

## Publication and cleanup

Workspace Git packages the candidate commit in a Git bundle. The controller checks the outgoing changes and expected remote head, then pushes the validated commit from its private repository. Only the controller has the GitHub write token. The first published change for an issue opens a draft PR.

The controller posts the result on the issue or PR that received the command. It retries comment and progress label delivery independently of OpenCode.

On closure, `abi-cli` calls `POST /tasks/finalize`. Closure or inactivity (48 hours by default) stops new work and cancels queued executions. The controller waits for active work to stop before running any required tag cleanup with the saved task environment. A missing or failing command leaves cleanup pending for retry. The controller clears the environment on finalization. In the [recommended jai configuration](server-installation.md#execution-commands), tag commands have no access to the worktree. The worktree and OpenCode session remain on disk.
