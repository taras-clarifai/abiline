# Abiline

Abiline is a self-hosted coding agent orchestrator. The goal is to bring the GitHub Copilot workflow to any code hosting platform: ask for a change on an issue, review a pull request and keep working in the same conversation. Today Abiline connects GitHub Actions to OpenCode.

In Estonian, *abiline* (pronounced roughly **AH-bee-lee-neh**) means "assistant" and *abi* means "help". That's why you call the agent with `@abi`.

Start with a comment on an issue:

> @abi Add pagination to the users endpoint and update the API docs.

Or put `@abi task-start` on its own line in the description when opening a new issue. The rest of the description is the request. You can also specify a [code repository](docs/github-workflows.md#use-a-separate-code-repository) with `abi-repo:`, a [task tag](docs/github-workflows.md#server-managed-task-tags) with `abi-tag:` and an [effort level](docs/github-workflows.md#choose-an-effort-level) with `abi-effort: easy`, `default` or `hard`. Omit `abi-effort:` to use `default`.

Abiline runs OpenCode on your server, posts a result on the issue and opens a draft pull request if there are changes. Review the diff and ask for a follow-up on the PR:

> @abi Keep the existing response format and add a test for the last page.

OpenCode picks up the same conversation, workspace and branch. You decide when to merge.

Use `@abi task-status` to check progress, `@abi task-stop` to cancel the current run or `@abi task-restart Use cursor pagination instead.` to replace the request. To end the task and run cleanup while keeping the issue or PR open, post `@abi task-finish`. See [task controls](docs/github-workflows.md#control-a-task).

## What you run

- **Client:** GitHub Actions workflows use `abi-cli` to send requests, discussion context and closure events to the server. The job finishes as soon as the server accepts the request.
- **Server:** `abiline` queues work, runs OpenCode and publishes changes, progress labels and result comments back to GitHub.

**Authorize OpenCode once on the server.** It reuses your provider login across runs and keeps a separate conversation for each task. You can use your existing account without putting a model API key in GitHub Actions.

## Features

- Start work from a new issue, issue comments, PR comments or reviews. Continue on an existing PR, including one you opened yourself.
- Limit who can request work and how many tasks can run at once. Requests for the same task or branch run in order.
- Use a [task tag](docs/server-installation.md#task-tags) to provision a test database or other resources on the server and clean up on `@abi task-finish`, closure or inactivity.
- Run hooks when a workspace is created, before and after OpenCode runs, and before publishing changes.
- Keep tasks in a durable SQLite queue so a server restart does not lose pending requests.

## Security

The agent can run code from the repository. For production, use a Linux server with the supplied [systemd unit](docs/abiline.service) and a separate OS account for the trusted Actions runner. The [example configuration](docs/abiline.yaml) uses [jai](https://jai.scs.stanford.edu/) to isolate OpenCode, workspace Git, hooks and tag commands from the server's private files. Only the OpenCode jail gets the provider login.

Abiline also supports [raw mode](docs/server-installation.md#execution-commands). Commands run directly as the service account with **no filesystem isolation**. A separate Git checkout alone does not protect credentials or other tasks.

## Get started

1. [Install the server](docs/server-installation.md) and sign in to OpenCode inside jai.
2. [Install the client](docs/client-installation.md) and send your first request from GitHub.

See [architecture](docs/architecture.md) for the task lifecycle and [GitHub workflows](docs/github-workflows.md) for supported events and setup examples.
