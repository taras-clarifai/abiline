# Abiline

Abiline is a self-hosted coding assistant for GitHub and GitLab. Ask OpenCode for a change on an issue, review a draft pull or merge request and keep working in the same conversation.

In Estonian, *abiline* (pronounced roughly **AH-bee-lee-neh**) means "assistant" and *abi* means "help". That's why you call the agent with `@abi`.

Start with a comment on an issue:

> @abi Add pagination to the users endpoint and update the API docs.

Or put `@abi task-start` on its own line in the description when opening a new issue. The rest of the description is the request. You can also [choose a code repository, task tag or effort level](docs/tasks.md#choose-a-repository-task-tag-or-effort-level).

Abiline runs OpenCode on your server, posts the result on the issue and opens a draft pull request (PR) on GitHub or merge request (MR) on GitLab if there are changes. Review the diff and ask for a follow-up right there:

> @abi Keep the existing response format and add a test for the last page.

OpenCode picks up the same conversation, workspace and branch. You decide when to merge.

Use `@abi task-status` to check progress, `@abi task-stop` to cancel the current run or `@abi task-restart Use cursor pagination instead.` to replace the request. Post `@abi task-finish` to clean up local resources while keeping the issue, PR or MR open. A later request resumes the same task with a fresh checkout and OpenCode session. See [task commands](docs/tasks.md).

## Architecture

```text
GitHub Actions  --+
                  +--> trusted runner (abi-cli) --> Linux server (abiline) --> OpenCode
GitLab pipeline --+
```

- **Runner:** Use [GitHub Actions](docs/github.md) or a [GitLab dispatch pipeline](docs/gitlab.md). The job ends when the server accepts the request. Check the original thread for the result.
- **Server:** Run [one service](docs/server-installation.md) for either or both providers. GitHub supports a [GitHub App or personal access token](docs/github.md#1-configure-the-server). Keep repository credentials, the encryption key and the OpenCode login on the server. Give trusted runners only `ABI_AGENT_API_KEY`.
- **Tasks:** Each task has its own checkout and OpenCode conversation. Requests for the same task or branch run in order. Both providers share the queue and concurrency limits.

## Features

- Start work from an issue or an existing PR or MR, including one you opened yourself.
- [Schedule a recurring request](docs/tasks.md#recurring-issues) on one issue with `abi-keep-open: true`. Optionally [request auto-merge](docs/tasks.md#auto-merge) with `abi-cli run --issue 42 --auto-merge`.
- Ask OpenCode to address inline feedback in a [GitHub review](docs/github.md#request-changes-in-a-review) or a [GitLab MR comment](docs/gitlab.md#try-it).
- [Continue a task over SSH](docs/server-installation.md#opencode-session) with `abiline session TASK_ID`. Publish with `abiline publish TASK_ID` or leave the edits for the next `@abi` work request.
- Choose who can request work separately on GitHub and GitLab, and limit how many tasks can run at once.
- Use a [task tag](docs/server-installation.md#task-tags) to provision a test database or other resources on the server and clean up on `@abi task-finish`, inactivity or closure of the issue, PR or MR where the task started.
- Run hooks when a workspace is created, before and after OpenCode runs, and before publishing changes.
- Keep queued requests across server restarts.

## Security

**Authorize OpenCode on the server.** You can use your existing account without putting a model API key in CI.

The agent can run code from the repository. For production, use a Linux server with the supplied [systemd unit](docs/abiline.service) and a separate OS account for the trusted CI runner. The [example configuration](docs/abiline.yaml) uses [jai](https://jai.scs.stanford.edu/) and a [task launcher](docs/abiline-jai). Each task has separate writable homes for OpenCode, workspace Git and hooks. OpenCode uses a read-only installation. Follow-ups reuse the task's session until finalization removes the homes.

The launcher copies provider credentials from a dedicated login jail into each new OpenCode home. Repository code running there can access that task's conversations and provider credentials. Use only repositories you trust with that access.

Abiline also supports [raw mode](docs/server-installation.md#execution-commands). Commands run directly as the service account with **no filesystem isolation**. A separate Git checkout alone does not protect credentials or other tasks.

## Get started

**Already running Abiline?** [Upgrade from a shared OpenCode jail](docs/upgrading.md).

- **GitHub:** [Install the server](docs/server-installation.md), then [set up GitHub Actions](docs/github.md).
- **GitLab:** [Set up the server and dispatch project](docs/gitlab.md). Each participating project needs one webhook. Its CI configuration stays as it is.
- **Both:** [Configure one server for GitHub and GitLab](docs/server-installation.md#github-and-gitlab-on-one-server) and set up both clients.

See [local testing](docs/testing.md) to check your setup and [troubleshooting](docs/server-installation.md#troubleshoot-the-service) if a task fails.
