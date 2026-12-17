# Server installation

Run a single [abiline.service](abiline.service) on Linux. Production deployments require the supplied systemd unit for restart recovery. The server owns the GitHub write token, task queue and workspaces. OpenCode uses a persistent [jai](https://jai.scs.stanford.edu/) home for its provider login and conversations.

Run the commands from the Abiline checkout in one Bash shell with `sudo`. To try an existing OpenCode profile or test without a GitHub token, see [local testing](testing.md).

## 1. Build and create the account

Use Linux with systemd 248+, cgroup v2, local storage with id-mapped mounts, Make, Go 1.26, Git, curl, tar and OpenSSL. Install [jai](https://jai.scs.stanford.edu/install.html) system-wide with its setuid launcher and dedicated `jai` user. This setup was tested on Ubuntu 24.04 with systemd 255 and jai 0.3.

To cross-compile both binaries, use `make build GOOS=linux GOARCH=arm64` for 64-bit ARM or `make build GOOS=linux GOARCH=arm GOARM=7` for 32-bit ARMv7. Copy the binaries from `bin/` to the target machine before installing them. Use `abiline -version` to print the build's Git commit.

```sh
stat -fc %T /sys/fs/cgroup   # expect cgroup2fs
jai --version
make build
sudo install -m 0755 bin/abiline /usr/local/bin/
sudo useradd --create-home --user-group --shell /bin/bash abiline
sudo loginctl enable-linger abiline
loginctl show-user abiline -p Linger -p RuntimePath
sudo install -d -o abiline -g abiline -m 0711 /var/lib/abiline-worktrees
sudo install -d -o root -g abiline -m 0750 /etc/abiline
```

`abiline` is a regular user with a locked password and home `/home/abiline`. Expect `Linger=yes` and `RuntimePath=/run/user/<uid>`. Lingering provides this mount point for jai without an interactive login. The unit checks it before starting the controller and retries after five seconds if it is missing. Start with fresh state for this pre-release.

The unit creates `/var/lib/abiline` (0700) for `abiline.sqlite` and private Git repositories. The example puts worktrees outside that directory. Strict jai changes UID before entering a checkout, so it needs to traverse the separate parent (0711) without listing it. Each task directory stays private (0700).

## 2. Install OpenCode inside jai

Initialize the service user's profiles. Disable the optional interactive `.jairc` loader on this fresh account. The [OpenCode profile](opencode.conf) puts the private installer directory first on `PATH`. Git, hooks and tag commands use `default.conf` with separate jail names and homes.

```sh
as_abiline() (
  cd / || exit 1
  sudo -u abiline env -i HOME=/home/abiline PATH=/usr/local/bin:/usr/bin:/bin LANG=C.UTF-8 "$@"
)
as_abiline jai --init
as_abiline sed -i '/^script? \.jairc$/d' /home/abiline/.jai/.defaults
sudo install -o abiline -g abiline -m 0600 docs/opencode.conf /home/abiline/.jai/opencode.conf
agent() { as_abiline jai -C opencode -mstrict -D "$@"; }
agent bash -o pipefail -ec 'curl -fsSL https://opencode.ai/v2/install | bash -s -- --version 2.5.1 --no-modify-path'
agent sh -ec 'command -v opencode; opencode --version'
```

Expect `/home/abiline/.opencode/bin/opencode` inside jai and `opencode v2.5.1`. The `agent` helper uses `-D` to keep the checkout out of the jail during installation and login.

Sign in and check model access **inside the same jail the service will use**. Skip the login command if your provider does not require it.

```sh
agent opencode auth login --standalone
agent opencode auth list --standalone
agent opencode models --standalone
```

Choose a model available to that account and run the [standalone probe](testing.md#test-with-your-existing-opencode-profile) before enabling the service. A login in your host shell does not sign in the service jail. Preserve `/home/abiline/.jai/opencode.home` across upgrades. Abiline stores the session IDs, but OpenCode v2 keeps the provider login and conversations in its own database inside that home.

### Optional: Add OpenCode skills inside jai

Clone [addyosmani/agent-skills](https://github.com/addyosmani/agent-skills) once on the host. The `agent` helper copies the selected files into the jail's persistent home over stdin. The jail needs no access to the clone.

```sh
git clone https://github.com/addyosmani/agent-skills.git "$HOME/agent-skills"
```

Choose the [skill directories](https://github.com/addyosmani/agent-skills/tree/0.6.19/skills) after `--` or use `skills/` for the full set. Each install replaces `~/.config/opencode/skills/addyosmani/` inside jai, including any local edits there. Keep your own skills alongside that directory.

```bash
(
  set -eo pipefail
  git -C "$HOME/agent-skills" archive 0.6.19 -- skills/code-review-and-quality skills/test-driven-development |
    agent bash -ec '
      mkdir -p "$HOME/.config/opencode/skills"
      cd "$HOME/.config/opencode/skills"
      stage=$(mktemp -d .agent-skills.XXXXXXXX)
      trap "rm -rf -- $stage" EXIT
      tar -xf - -C "$stage" skills
      if [ -d addyosmani ]; then mv addyosmani "$stage/old"; fi
      mv "$stage/skills" addyosmani
    '
  agent env OPENCODE_LOG_LEVEL=DEBUG opencode models --standalone --print-logs 2>&1 |
    grep "skill source loaded.*/opencode/skills"
)
```

Look for `code-review-and-quality` and `test-driven-development` in the log. [OpenCode discovers these skills](https://opencode.ai/docs/skills) for every Abiline task and loads their instructions on demand. For example, comment `@abi Use the code-review-and-quality skill to review this PR.` For recurring requests, describe when to use each skill in your repository's `AGENTS.md`.

**To update**, run `git -C "$HOME/agent-skills" fetch --tags origin`, review the [new tag](https://github.com/addyosmani/agent-skills/tags) and rerun the install block with `0.6.19` replaced by that tag. `git archive` reads the tag directly, so you do not need to switch branches. Reinstalling removes obsolete files and any skills you omit from the selection.

### Optional: Install RTK inside jai

[RTK](https://github.com/rtk-ai/rtk) shortens the output of supported shell commands before OpenCode reads it. Use the `agent` helper above to install RTK alongside OpenCode on the jail's `PATH` and enable its plugin for all tasks. Both tools use the private `opencode.home` and need no extra jai directory grants.

```sh
agent bash -o pipefail -ec '
  curl -fsSL https://raw.githubusercontent.com/rtk-ai/rtk/v1.3.0/install.sh |
    RTK_VERSION=v1.3.0 RTK_INSTALL_DIR="$HOME/.opencode/bin" sh
'
agent rtk --version
agent rtk init -g --opencode --hook-only --no-patch
agent rtk hook opencode --agent build 'git status'
```

Expect `rtk 1.3.0` and `{"command":"rtk git status"}`. The last command checks the rewrite without running Git. OpenCode loads `~/.config/opencode/plugins/rtk.ts` automatically on the next run. Skip the installer's manual Claude Code step. After a task runs supported shell commands, check `agent rtk gain --history` for recent rewrites and estimated token savings.

## 3. Configure the server

```sh
sudo install -o root -g abiline -m 0640 docs/abiline.yaml /etc/abiline/abiline.yaml
sudoedit /etc/abiline/abiline.yaml
```

In the [annotated YAML](abiline.yaml):

- Replace `your-github-login` in `allowed_usernames` with the GitHub accounts allowed to request work. The server checks authors across all repositories, ignoring case. An empty or omitted list allows any verified author.
- Set `agent.default_model` to the model you selected, or omit it to use OpenCode's default. Optionally set [models and reasoning by effort level](#effort-levels).
- Keep `JAI_` reserved and the strict launchers in place. Do not grant the jails access to the state root, worktree parent or other homes. Strict mode does not restrict networking.
- Configure [task tags](#task-tags) for projects that need setup or cleanup. Untagged tasks run neither command.

Authenticated API requests share a server-wide limit of one request per second with a burst of five. Failed authentication and unmatched routes share a separate limit of the same size. Requests above their limit receive HTTP 429; `abi-cli` retries them automatically.

`server.max_queued` caps executions waiting to start across all tasks and defaults to 100. Running executions do not count toward this limit. A full queue rejects new task reservations and submissions (including restart requests that would queue a replacement) with HTTP 409 and `task queue is full`. Replaying an accepted submission still returns its original receipt.

For hooks, install each script with `sudo install -o root -g abiline -m 0640 before-run.sh /etc/abiline/` (adjust the filename for each phase) and enable the matching YAML paths. The controller reads the files and passes them on stdin. The scripts need no executable bit or jail access to `/etc/abiline`.

Create a fine-grained GitHub personal access token (PAT) for the selected repositories under one owner. Grant **Contents**, **Issues** and **Pull requests** read/write and **Metadata** read. Use a separate automation account so you can review its PRs.

Leave **Workflows** disabled unless you want Abiline to publish changes to `.github/workflows/`. For those changes, also grant **Workflows: Read and write** on the server PAT. **Actions** write access is not required. The GitHub Actions runner token does not push commits.

Generate the two independent keys **once** and fill in `GITHUB_PAT` in the editor:

```sh
sudo sh -euC <<'SH'
umask 077
api=$(openssl rand -hex 32)
key=$(openssl rand -base64 32)
cat > /etc/abiline/credentials.env <<EOF
# Shared bearer key: copy only this value to the protected GitHub environment's ABI_AGENT_API_KEY secret.
ABI_AGENT_API_KEY=$api
# Independent 32-byte key: back up separately from SQLite to recover saved tasks.
TASK_ENCRYPTION_KEY=$key
# Controller-only fine-grained token for GitHub API calls and Git transport.
GITHUB_PAT=
EOF
SH
sudoedit /etc/abiline/credentials.env
```

## 4. Start and verify

For shared hosts, [abiline.service](abiline.service) includes commented examples of CPU, memory and swap limits for the controller and all its subprocesses. Uncomment and tune them to fit your host, or reduce `max_concurrent` in [abiline.yaml](abiline.yaml).

```sh
sudo systemd-analyze verify docs/abiline.service
sudo install -m 0644 docs/abiline.service /etc/systemd/system/abiline.service
sudo systemctl daemon-reload
sudo systemctl enable --now abiline.service
sudo systemctl status abiline.service --no-pager
curl -i --retry 10 --retry-connrefused --retry-delay 1 -X POST http://127.0.0.1:8765/tasks/init
sudo journalctl -u abiline.service -b -n 30 --no-pager
```

Expect `active (running)`, `systemd restart recovery enabled`, `listening` and HTTP `401` without a key. Run the [jail checks](testing.md#test-all-four-jails) as the service user, then continue with [client installation](client-installation.md).

## Effort levels

Under `agent.effort_levels`, set a `model` and an optional `reasoning_level` for each [issue effort level](github-workflows.md#choose-an-effort-level) you want to configure. You can use the same model with different reasoning levels:

```yaml
agent:
  effort_levels:
    easy:
      model: provider/small
    medium:
      model: provider/standard
      reasoning_level: low
    hard:
      model: provider/standard
      reasoning_level: high
```

Tasks without an explicit level use `medium`. If the selected level is missing from `effort_levels`, Abiline uses `agent.default_model` and `agent.default_reasoning_level`, or lets OpenCode choose if no default model is set.

Each configured level replaces both defaults. For `easy` above, Abiline passes `--model provider/small` without a reasoning variant. For `hard`, it passes `--model provider/standard#high`. Use a variant supported by the model.

If upgrading from `agent.effort_models`, rename it to `agent.effort_levels` and split each `provider/model#variant` value into `model: provider/model` and `reasoning_level: variant`.

## Execution commands

The [example configuration](abiline.yaml) explicitly selects strict jai for each command it enables. Omitting a launcher selects the **raw defaults** below. Raw commands run as the service account and can read its files, even with a filtered environment. This matters for workspace Git as well as OpenCode: the agent can change Git configuration to run external programs.

| Setting | Default | What the server supplies |
|---|---|---|
| `agent.opencode_command` | `[opencode]` | `run --standalone --session ID --format json`, optional `--model provider/model#variant`, prompt on stdin in the worktree, task and passthrough variables |
| `workspace.git_command` | `[/usr/bin/git]` | Git options and arguments for inspecting the worktree, committing changes and creating bundles |
| `hooks.command` | `[/bin/sh, -s]` | Operator script on stdin in the worktree, with task variables |
| `task_tags.<name>.setup` | Disabled | Task ID as the last argument in `/`, with only `PATH`, `HOME` and `LANG` |
| `task_tags.<name>.cleanup` | Disabled | Task ID as the last argument in `/`, with any saved task variables |

Use a YAML list of literal arguments. The server resolves the first item on `PATH` or accepts an absolute executable path. It checks executability at startup without running the command, expanding shell syntax or adding isolation flags. Wrappers must forward arguments, stdin, stdout and exit status.

**Task variables** come only from tag setup. The server encrypts them for reuse across executions and cleanup. **Passthrough variables** come from the service environment. The server reads the names listed in `agent.passthrough_environment` on each run and forwards their values only to OpenCode. Workflows cannot supply either set.

### Task tags

Configure setup, cleanup or both under `task_tags`. Names must start with a letter or digit and contain 1 to 64 lowercase ASCII letters, digits, hyphens or underscores. Install the commands on the server before [selecting a tag](github-workflows.md#server-managed-task-tags).

```yaml
task_tags:
  postgres:
    repositories: [my-org/backend]
    setup: [jai, -C, default, -mstrict, -j, abiline-postgres, -D, /opt/abi/postgres/setup.sh]
    cleanup: [jai, -C, default, -mstrict, -j, abiline-postgres, -D, /opt/abi/postgres/cleanup.sh]
```

`repositories` matches the source repository, even when the issue lives elsewhere. For a PR it matches the PR's repository. Supply a nonempty list of exact `owner/repo` names (case-insensitive) or omit it to allow all sources. The server checks access at reservation, submission, execution and cleanup.

For this example, install [setup.sh](examples/postgres/setup.sh) and [cleanup.sh](examples/postgres/cleanup.sh) as root-owned executables at the paths above. Both derive the database name from the task ID (`$1`). Configure `createdb` and `dropdb` in the tag jail with a login that can create and drop its own test databases. Keep administrator credentials and private ownership records inside that jail.

Each command has the `hooks.timeout_seconds` deadline:

- **Setup** runs once before `hooks.after_create`. Leave stdout empty or write a JSON object of strings such as `{"DB_NAME":"abi_task_example"}` (256 KiB total, 32 KiB per value). Duplicate names, reserved names, passthrough names and null values fail setup. Failed or interrupted setup blocks further runs.
- **Cleanup** runs after active work stops on closure or idle expiry. With setup configured, cleanup is due only if setup started, even if it failed. A cleanup-only tag requires cleanup after any accepted submission, even if the first execution never ran. Make cleanup idempotent and tolerate missing resources and setup output.

Reservations record which commands are required. Keep the tag, repository access and commands available until tasks finish. Missing, denied or failed cleanup leaves the task in `finalizing` with its encrypted variables intact for retry.

### Non-secret CI settings

By default, any nonempty value from tag setup blocks publication if it appears in outgoing Git content. For ordinary settings that are public across all projects on this server, list their exact variable names in `abiline.yaml`:

```yaml
environment:
  publishable_names: [CI_DATABASE_MODE, NODE_VERSION]
```

Result comments still redact these values. Controller credentials, passthrough variables, unlisted setup variables and literal credential checks still block publication, even if a listed variable has the same value.

## Troubleshoot the service

### Debugging

The server writes JSON logs at DEBUG level and above. Follow a task across requests, OpenCode, Git publication and result delivery, or filter by `execution_id` for a single run:

```bash
task=task_REPLACE_ME
sudo journalctl -u abiline.service --no-pager -o cat | jq -Rc --arg task "$task" 'fromjson? | select(.task_id == $task)'
```

Follow OpenCode activity for an issue or PR by its repository and number:

```bash
ref='owner/repo#42'
sudo journalctl -fu abiline.service -o cat | jq --unbuffered -Rc --arg ref "$ref" 'fromjson? | select(.session_id != null and (.github_issue == $ref or .github_pr == $ref))'
```

Each active run logs an `OpenCode heartbeat` every 30 seconds. `elapsed_seconds` measures time since the run started. `quiet_seconds` measures time since the last session event, or since startup if `last_event` is `none`. A long model response or tool call can be quiet even when the run is healthy.

`steps` counts steps started and `tool_calls` counts tools that finished or failed in this execution. `last_tool` is the last tool to report a result. Unknown event and tool names appear as `other`. `OpenCode retry scheduled` reports the attempt and next retry time, and `OpenCode waiting for background jobs` reports the job count as soon as OpenCode announces the wait.

Look for `request rejected` at WARN level. The `error` field contains the reason returned to `abi-cli`. Match `request_id` to the Actions log. Repeated HTTP 429 warnings for failed authentication and unmatched routes are limited to one per second. Authenticated requests log every rejection.

Look for `publication attempt failed` and `execution finished` at ERROR level. `publication_write` identifies the last authorized write (`push` or `draft`); an empty value means no write was authorized. `workflow_changes` indicates whether the outgoing history touched `.github/workflows/`. Git rejection reasons are classified without logging raw hook output. For API failures, check `github_status` and `github_request_id`.

### OpenCode session

Get session ID from logs or from SQLite:

```bash
sudo -u abiline sqlite3 -readonly -header -column /var/lib/abiline/abiline.sqlite '
SELECT id AS task_id, origin_repository, origin_number,
       pull_number, session_id
FROM tasks
ORDER BY created_at DESC
LIMIT 20;
'
```

Setup helper:

```bash
as_abiline() (
  cd / || exit 1
  sudo -u abiline env -i HOME=/home/abiline PATH=/usr/local/bin:/usr/bin:/bin LANG=C.UTF-8 "$@"
)
agent() { as_abiline jai -C opencode -mstrict -D "$@"; }
```

Session messages:

```bash
agent opencode session export --standalone "$sid" | jq '.messages' | less
```

Logs:

```bash
log=/home/abiline/.jai/opencode.home/.local/share/opencode/log/opencode.log

sudo grep -F "$sid" "$log" | less
```

### Problems

Follow `sudo journalctl -fu abiline.service`. After editing YAML or credentials, run `sudo systemctl restart abiline.service`. For unit changes, run `sudo systemctl daemon-reload` first.

| Symptom | Check |
|---|---|
| `controller stopped` with `invalid YAML configuration` | Check the `error` field for the file path, reason and line number when the YAML parser provides one. |
| `active` but connection refused just after start | `Type=exec` reports success when the controller starts. It opens the listener after database startup and recovery. Use the retrying probe above and look for `listening` in the current invocation. |
| Startup loop or `NAMESPACE` failure | Check `sudo systemctl cat abiline.service`, the installed binary and `/home/abiline/.jai`. Credentials must be root-only (0600); YAML must be readable by `abiline`. Check the first error in the journal. |
| `startup recovery failed for task` and `Encrypted task data could not be read` | Check that `TASK_ENCRYPTION_KEY` matches the database. Restore the original key from backup and restart. A new random key cannot decrypt existing tasks. |
| `can't cd to /run/user/...` in `ExecStartPre` or jai `move_mount` fails there | Check `loginctl show-user abiline -p Linger -p RuntimePath` and `systemctl status "user-runtime-dir@$(id -u abiline).service"`. Restore lingering with `sudo loginctl enable-linger abiline`. Keep `ProtectHome=read-only` and `ReadWritePaths`; `ProtectHome=yes` hides the required paths. |
| `jai: filesystem error: cannot make canonical path` for `/home/abiline/.config/opencode` or a similar path | Remove extra `dir`, `dir!` and `rdir` grants for OpenCode and RTK from the jai profile. These refer to host directories. Use the [supplied profile](opencode.conf) and run `agent true` to verify jai starts before retrying the installation. |
| jai works manually but fails in the unit | Compare `sudo systemctl cat abiline.service` with the [example](abiline.service). `NoNewPrivileges=yes` disables jai's setuid launcher. Check for additional mount or namespace restrictions. |
| `chdir: Permission denied` or Git/hook failure | Check `sudo namei -l /var/lib/abiline-worktrees` and [test the launchers](testing.md#test-all-four-jails). The server accepts an existing absolute, symlink-free directory owned by `abiline` (0700 or 0711). Use 0711 for the example's strict jai parent, 0700 for each task. Changing the parent does not move existing worktrees. |
| A setup or passthrough variable is missing | jai 0.3 filters names including `DATABASE_URL`, `*_TOKEN` and `*_API_KEY` even when Abiline forwards them. `DB_NAME` passes by default. If needed, add `setenv NAME` after `conf .defaults` only in the profile that needs it. `default.conf` is shared by Git, hooks and tag commands. |
| OpenCode fails or reaches a usage limit | Run the [standalone probe](testing.md#test-with-your-existing-opencode-profile) in the service profile. A listed model may still refuse requests. |
| Recovery message missing or work on hold | Use one [abiline.service](abiline.service) on cgroup v2. Check `sudo systemd-cgls --unit abiline.service`. Keep `KillMode=control-group`, `SendSIGKILL=yes`, `Delegate=no`. See [recovery](#recovery) before intervening. |
| `hook changed repository files or the workspace could not be verified` | Keep scratch files under `.abiline/`. Hooks must leave other files and the index unchanged. A timeout can also prevent the final Git check and leave `hook_in_progress` set. Check `hooks.timeout_seconds`, verify inactivity and inspect the workspace before reconciling it. |
| Publication blocked | Abiline automatically stages new files. Keep local artifacts under `.abiline/` or exclude them with Git ignore rules. Check for conflicting staged and unstaged changes, credential paths, private key headers and literal npm credentials. Short or common task and passthrough values can also trigger secret checks. See [non-secret CI settings](#non-secret-ci-settings). |
| Git push rejected | Check the rejection reason and the PR head branch's rules. For a workflow edit, check **Workflows** on the server PAT. Updating the token does not retry an already failed execution. See [recovery](#recovery) to retrieve the commit. |

## Recovery

- **Missing receipt:** [Replay the saved submission](github-workflows.md#logs-and-recovery) if the state file contains a confirmed task ID. Otherwise rerun the original workflow to recover its reservation before closure or expiry. An unsubmitted reservation runs no tag commands.
- **Interrupted setup:** Check the journal and the tag jail's records for the task ID. The server will not repeat setup. Restore missing commands or repository access before retrying cleanup.
- **Interrupted execution:** After a reboot or verified restart of the same unit, the server marks interrupted runs failed, retries idempotent cleanup and resumes pending publication without rerunning OpenCode. It checks remote commits and draft PRs before repeating writes. An uncertain push can hold the branch and delay cleanup.
- **Work on hold:** If the server cannot verify that prior processes stopped, it logs the affected IDs. Pause dispatch, verify inactivity and check GitHub for changes before intervening. Attempts without a recorded boot ID need manual reconciliation even after reboot. Preserve the database, private Git repository and worktree, including unpublished changes. Follow-ups require the expected clean branch.

### Recover a rejected commit

For a concurrent push, check the result comment first. If it names `refs/abiline/unpublished/<execution_id>`, the user can [retry in the same task](github-workflows.md#logs-and-recovery). If the issue branch already existed before the first confirmed push, verify who owns `agent/<task_id>` and preserve any existing work. Abiline will not adopt that branch by name. If a published branch disappeared or diverged before PR linkage, restore its confirmed history before retrying.

The controller pins the validated commit in its private Git repository under `refs/abiline/candidates/<execution_id>`. For a failed PR update, inspect the changes from the last published head and export a bundle for review in a trusted checkout. Use the `task_id` and `execution_id` from the journal and the original PR head SHA as `base`. The bundle requires that base commit in the receiving checkout.

```bash
task=task_REPLACE_ME
execution=exec_REPLACE_ME
base=REPLACE_WITH_ORIGINAL_PR_HEAD_SHA
repo=/var/lib/abiline/repositories/$task
ref=refs/abiline/candidates/$execution
sudo -u abiline git -C "$repo" log --oneline --name-status "$base..$ref"
(umask 077; sudo -u abiline git -C "$repo" bundle create - "$ref" "^$base" > "$execution.bundle")
```

In the trusted checkout, run `git fetch /path/to/exec_REPLACE_ME.bundle refs/abiline/candidates/exec_REPLACE_ME` and inspect `git show FETCH_HEAD`. Publishing manually does not update Abiline's recorded head. Keep the task on hold until the worktree, recorded head and remote have been reconciled.
