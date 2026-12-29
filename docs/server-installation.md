# Server installation

Install one [systemd service](abiline.service) for [GitHub](github.md), [GitLab](gitlab.md) or [both](#github-and-gitlab-on-one-server). Run the commands from the Abiline checkout in one Bash shell with `sudo`. To try OpenCode first, see [local testing](testing.md).

**Existing installations:** If tasks share an OpenCode jail, follow the [step-by-step upgrade guide](upgrading.md) before replacing the server.

## 1. Build and create the account

Use Linux with systemd 248+, cgroup v2, local storage with id-mapped mounts, Make, Go 1.26, Git, curl, tar, GNU coreutils, GNU findutils and OpenSSL. [Merging the base branch](tasks.md#merge-the-base-branch-before-a-run) requires Git 2.38+ on the server. Install [jai](https://jai.scs.stanford.edu/install.html) system-wide with its setuid launcher and dedicated `jai` user.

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

Check for `Linger=yes` and `RuntimePath=/run/user/<uid>`. Keep `/var/lib/abiline` private (`0700`). Use a separate worktree parent (`0711`) so jai can enter each checkout.

For ARM, replace `make build` with `make build GOOS=linux GOARCH=arm64` or `make build GOOS=linux GOARCH=arm GOARM=7`. Copy the binaries from `bin/` to the target host. Check the installed revision with `abiline -version`.

## 2. Install OpenCode and the task launcher

Obtain [OpenCode](https://opencode.ai/docs/) v2.5.1 for the server and verify its digest separately. The example uses the executable from your own account. Adjust the source path if needed. Install the executable and [launcher](abiline-jai) as root so the service and tasks cannot modify them.

```bash
sudo install -d -o root -g root -m 0755 /opt/abiline/bin
sudo install -o root -g root -m 0755 "$HOME/.opencode/bin/opencode" /opt/abiline/bin/opencode
sudo install -o root -g root -m 0755 docs/abiline-jai /usr/local/bin/abiline-jai
```

Initialize the new account, disable the interactive `.jairc` loader and install the [OpenCode profile](opencode.conf). Create the host configuration directory before using the profile. Jai mounts it read-only for shared skills and configuration. Keep secrets out of it.

```sh
as_abiline() (
  cd / || exit 1
  sudo -u abiline env -i HOME=/home/abiline PATH=/usr/local/bin:/usr/bin:/bin LANG=C.UTF-8 "$@"
)
as_abiline jai --init
as_abiline sed -i '/^script? \.jairc$/d' /home/abiline/.jai/.defaults
as_abiline mkdir -p -m 0700 /home/abiline/.config/opencode
sudo install -o abiline -g abiline -m 0600 docs/opencode.conf /home/abiline/.jai/opencode.conf
agent() { as_abiline jai -C opencode --storage=/home/abiline/.jai -mstrict -D -j abiline-login "$@"; }
agent sh -ec 'command -v opencode; opencode --version'
```

Expect `/opt/abiline/bin/opencode` and `opencode v2.5.1`. Sign in **inside the login jail**. Use a dedicated account with only the providers needed by tasks. Skip login if your provider does not require it.

```sh
agent opencode auth login --standalone
agent opencode auth list --standalone
agent opencode models --standalone
```

Check your model with the [standalone probe](testing.md#probe-the-model). Keep `abiline-login` for administration only. On the first run, the launcher pipes `auth export` from this jail into `auth import` in the task's new jail, with no checkout mounted or task variables passed. It copies all saved provider credentials, never the session database. Follow-ups reuse the task home, including any token refreshes. Login changes apply to new homes only. For unattended tasks, use credentials that support independent clients. See [provider authentication failures](#provider-authentication-failures) for recovery.

Repository subprocesses inside the OpenCode jail can read its credentials and session data. Git and hook jails receive neither. Strict jai does not restrict networking.

### Upgrading from a shared jail

The new server rejects direct `jai` commands for OpenCode, Git and hooks that lack a `"{task_id}"` argument. Existing conversations do not migrate automatically. Follow the [upgrade guide](upgrading.md) to back up your installation, switch launchers and verify isolation.

### Optional: Add shared OpenCode skills

Install `skills/`, `agents/`, `commands/` and `references/` together from [agent-skills](https://github.com/addyosmani/agent-skills). OpenCode discovers [slash commands](https://opencode.ai/docs/commands) as Markdown. The install block uses Python 3.11+ on the host to convert the upstream TOML commands to `.md` files alongside the originals. Clone the repository once and use the same Bash shell as the `as_abiline` and `agent` helpers from step 2.

```sh
git clone https://github.com/addyosmani/agent-skills.git "$HOME/agent-skills"
```

If an older installation created `skills/addyosmani/`, move it outside the discovery path once to avoid duplicate IDs:

```bash
as_abiline bash -ec '
  old="$HOME/.config/opencode/skills/addyosmani"
  if [ -d "$old" ]; then
    backup=$(mktemp -d "$HOME/agent-skills-backup.XXXXXXXX")
    mv "$old" "$backup/"
  fi
'
```

For both installation and updates, set `ref=HEAD` for the latest commit on the remote default branch or `ref=refs/tags/0.6.19` for a [specific release](https://github.com/addyosmani/agent-skills/tags). Each run fetches the selected revision and extracts all four directories directly into `/home/abiline/.config/opencode`. Matching files are overwritten. Keep local files under different names and remove obsolete files separately.

```bash
(
  set -eo pipefail
  ref=HEAD
  cd "$HOME/agent-skills"
  git fetch origin "$ref"
  commit=$(git rev-parse --verify 'FETCH_HEAD^{commit}')
  git log -1 --oneline "$commit"
  config=/home/abiline/.config/opencode
  git archive "$commit" -- skills/ agents/ commands/ references/ |
    as_abiline tar -xf - -C "$config"
  git ls-tree -r --name-only "$commit" -- commands/ | as_abiline python3 -c '
import json, sys, tomllib
from pathlib import Path

for name in sys.stdin:
    src = Path(sys.argv[1]) / name.rstrip("\n")
    if src.suffix != ".toml":
        continue
    cmd = tomllib.loads(src.read_text(encoding="utf-8"))
    description = json.dumps(cmd["description"], ensure_ascii=False)
    text = f"---\ndescription: {description}\n---\n\n" + cmd["prompt"]
    src.with_suffix(".md").write_text(text, encoding="utf-8")
' "$config"
  as_abiline ls -1 "$config"/{skills,agents,commands,references}
  agent ls -1 "$config"/{skills,agents,commands,references}
  agent env OPENCODE_LOG_LEVEL=DEBUG opencode models --standalone --print-logs 2>&1 |
    grep "skill source loaded.*/opencode/skills"
)
```

The host and login jail should list the same files in all four directories. If only the host shows them, check for `rdir .config/opencode` in `/home/abiline/.jai/opencode.conf`. Look for the installed IDs in the `skills` list in the log. Request a [skill](https://opencode.ai/docs/skills) by ID in a comment or in the repository's `AGENTS.md`.

Check that both listings include `commands/planning.md` alongside `commands/planning.toml`. In an [interactive OpenCode session](#opencode-session), type `/` and look for `/planning`, `/spec` and `/ship`. Use `/reload` if the session was open during installation. Abiline sends issue comments as prompt text, so ask for the corresponding skill by ID there, for example `@abi Use the planning-and-task-breakdown skill to plan this change.`

### Optional: Install RTK

RTK shortens shell command output. Install the binary alongside OpenCode and generate its plugin as `abiline` on the host. The login and task jails share `/home/abiline/.config/opencode/plugins/rtk.ts` read-only. RTK history is private to each task.

Run the [official RTK installer](https://github.com/rtk-ai/rtk/blob/master/install.sh) on the server as your own user. It detects the architecture, selects the release asset and verifies its checksum. Use the same block for updates. The installer defaults to the latest release; to pin a version, run `export RTK_VERSION=v1.3.0` first.

```bash
(
  set -eo pipefail
  tmp=$(mktemp -d)
  trap 'rm -rf -- "$tmp"' EXIT
  curl -fsSL https://raw.githubusercontent.com/rtk-ai/rtk/refs/heads/master/install.sh |
    RTK_INSTALL_DIR="$tmp" PATH="$tmp:$PATH" sh
  sudo install -o root -g root -m 0755 "$tmp/rtk" /opt/abiline/bin/rtk
  as_abiline env PATH=/opt/abiline/bin:/usr/local/bin:/usr/bin:/bin \
    rtk init -g --opencode --hook-only --no-patch
  agent rtk --version
  agent rtk hook opencode --agent build 'git status'
  agent opencode models --standalone --print-logs 2>&1 |
    grep 'loading plugin.*/plugins/rtk.ts'
)
```

Expect the installed version, `{"command":"rtk git status"}` and an OpenCode log entry loading `plugins/rtk.ts`. The manual `settings.json` step printed by RTK is for Claude Code only. Abiline starts a new standalone OpenCode process on each run.

## 3. Configure the server

**Upgrading:** Follow the [shared jail migration](upgrading.md) if needed. Keep your server keys. Rename `server:` to `network:` and move `max_queued` to the top level beside `max_concurrent`. Keep `host`, `port` and any Unix socket settings under `network:`. The service rejects the old layout.

**New installation only:** Copy the [example configuration](abiline.yaml) and generate two independent keys:

```sh
sudo install -o root -g abiline -m 0640 docs/abiline.yaml /etc/abiline/abiline.yaml
sudo sh -euC <<'SH'
umask 077
api=$(openssl rand -hex 32)
key=$(openssl rand -base64 32)
cat > /etc/abiline/credentials.env <<EOF
# Share only this bearer key with the trusted CI runners.
ABI_AGENT_API_KEY=$api
# Independent 32-byte key: back up separately from SQLite to recover saved tasks.
TASK_ENCRYPTION_KEY=$key
# Server only. Omit unused tokens, including GITHUB_PAT when using a GitHub App.
GITHUB_PAT=
GITLAB_TOKEN=
EOF
SH
```

Run `sudoedit /etc/abiline/abiline.yaml /etc/abiline/credentials.env`:

1. Configure credentials and allowed users for [GitHub](github.md#1-configure-the-server), [GitLab](gitlab.md#server) or [both](#github-and-gitlab-on-one-server). Remove unused provider blocks. With neither block, GitHub is enabled by default.
2. Set `agent.effort_levels.default.model` to your tested model, or omit `effort_levels` to let OpenCode choose. See [effort levels](#effort-levels).
3. Keep the strict jai launchers and the `JAI_` reserved prefix. Do not grant jails access to the state directory, worktree parent or other homes. Strict mode does not restrict networking.
4. Set `max_concurrent` for running requests (default `2`) and `max_queued` for waiting requests (default `100`). A full queue rejects new work with `409`. Retry once space is available. For rate limits (`429`), `abi-cli` retries up to five times.

Back up `TASK_ENCRYPTION_KEY` separately from the state directory. Share only `ABI_AGENT_API_KEY` with trusted runners.

### GitHub and GitLab on one server

Configure a [GitHub App or PAT](github.md#1-configure-the-server) and set the [GitLab token](gitlab.md#gitlab-personal-access-token) in `GITLAB_TOKEN` in `/etc/abiline/credentials.env`. Include both blocks in `/etc/abiline/abiline.yaml`. This example uses `GITHUB_PAT`; for an App, add the [app settings](github.md#github-app) under `github` instead of setting `GITHUB_PAT`:

```yaml
github:
  allowed_usernames: [alice]
gitlab:
  url: https://gitlab.example.com
  allowed_usernames: [alice.smith]
  allowed_groups: [example/team, another-org]
```

Use the same `ABI_AGENT_API_KEY` for both runners. Each can use a different `ABI_SERVER_URL`. Both share execution limits, OpenCode settings, hooks and task tags. [Prefix restricted tag repositories](#task-tags) with `github:` or `gitlab:`.

### Unix socket

To reach Abiline from a container on the same host without host networking, add `unix_socket` to the existing `network` block in `/etc/abiline/abiline.yaml`:

```yaml
network:
  unix_socket: /run/abiline/abiline.sock
```

Keep loopback HTTP enabled. Set `ABI_SERVER_URL=unix:///run/abiline/abiline.sock` on the runner. Both connections require the API key.

The [supplied unit](abiline.service) creates `/run/abiline` with mode `0750`. For upgrades, install both binaries and the updated unit, or add these settings with `sudo systemctl edit abiline.service`:

```ini
[Service]
RuntimeDirectory=abiline
RuntimeDirectoryMode=0750
```

On a new installation, complete [step 4](#4-start-and-verify) first. Then verify on the host:

```sh
sudo systemctl daemon-reload
sudo systemctl restart abiline.service
sudo curl --unix-socket /run/abiline/abiline.sock -i -X POST http://localhost/events
```

Expect HTTP `401` without a key when GitLab is enabled. For GitHub alone, use `/tasks/init`. For a [GitLab Docker executor](gitlab.md#docker-executor-on-the-abiline-host), mount the runtime directory into the job container.

The default socket mode is `0660`. For another path, use an unused absolute path in a dedicated directory owned by the service account and not writable by group or others. For remapped container IDs, follow [Docker user namespace remapping](gitlab.md#docker-user-namespace-remapping).

## 4. Start and verify

On shared hosts, adjust the optional CPU, memory and swap limits in [abiline.service](abiline.service) before installing it. For GitLab alone, replace `/tasks/init` with `/events` in the probe.

```sh
sudo systemd-analyze verify docs/abiline.service
sudo install -m 0644 docs/abiline.service /etc/systemd/system/abiline.service
sudo systemctl daemon-reload
sudo systemctl enable --now abiline.service
sudo systemctl status abiline.service --no-pager
curl -i --retry 10 --retry-connrefused --retry-delay 1 -X POST http://127.0.0.1:8765/tasks/init
sudo journalctl -u abiline.service -b -n 30 --no-pager
```

Expect `active (running)`, `systemd restart recovery enabled`, `listening` and HTTP `401` without a key. Run the [jail checks](testing.md#test-all-four-jails) as the service user, then set up [GitHub Actions](github.md#2-install-the-runner), the [GitLab dispatch project](gitlab.md#dispatch-project) or both.

After editing the configuration or credentials on a running server, run `sudo systemctl restart abiline.service`.

## Effort levels

To support [issue effort levels](tasks.md#choose-a-repository-task-tag-or-effort-level), set `default` under `agent.effort_levels`. Add `easy` or `hard` to override it. Replace the sample model IDs with models available in the service jail.

```yaml
agent:
  effort_levels:
    default:
      model: provider/standard
      reasoning_level: low
    easy:
      model: provider/small
    hard:
      model: provider/standard
      reasoning_level: high
```

Missing levels use `default`. Each configured level replaces both settings. Set `reasoning_level` only if the model supports that variant.

## Execution commands

Keep the strict jai commands in [abiline.yaml](abiline.yaml) for filesystem isolation. **Omitting a launcher runs the raw command as the service account**, with access to its files. This includes Git, which can run external programs from repository configuration.

| Setting | Raw default | How to configure it |
|---|---|---|
| `agent.opencode_command` | `[opencode]` | Provide the launcher and executable. Leave `run`, session and model flags to Abiline. |
| `workspace.git_command` | `[/usr/bin/git]` | Run Git in a separate jail from OpenCode. |
| `workspace.cleanup_command` | Disabled | Trusted host command. Accept the task ID as the last argument and delete only that task's launcher state. |
| `hooks.command` | `[/bin/sh, -s]` | Read the script from stdin in the worktree. |
| `task_tags.<name>.setup` | Disabled | Accept the task ID as the last argument. Run from `/` with `PATH`, `HOME` and `LANG`. |
| `task_tags.<name>.cleanup` | Disabled | Accept the task ID as the last argument. Run from `/` with any saved task variables. |

Use a YAML list of literal arguments. Start with an absolute executable path or a command on `PATH`. In the OpenCode, Git and hook command lists, a whole argument `"{task_id}"` is replaced with the controller-generated task ID. Using it requires `workspace.cleanup_command`. There is no shell expansion. Wrappers must forward arguments, stdin, stdout and exit status.

The supplied launcher names the jails `abiline-agent-<task_id>`, `abiline-git-<task_id>` and `abiline-hooks-<task_id>`. It pins storage to `~/.jai` for the service, overriding profile `storage` settings. Abiline rejects `JAI_CONFIG_DIR` in tag output and `agent.passthrough_environment` so task homes and cleanup use the same directory. Keep the homes and readiness markers across service restarts. Custom wrappers must enforce their own isolation.

On finish, closure or expiry, Abiline waits for active work to stop and runs workspace cleanup from `/` with `PATH`, `HOME` and `LANG`. Abiline appends the task ID, so omit `"{task_id}"` from `workspace.cleanup_command`. This also covers untagged tasks and failed workspace preparation. Eligible tag cleanup follows even if workspace cleanup fails, unless process inactivity cannot be confirmed. Each command has the `hooks.timeout_seconds` deadline. Missing or failed cleanup leaves the task in `finalizing` and both commands may run again. Make both safe to repeat.

After cleanup commands succeed, Abiline removes the task worktree and private Git repository, including unpublished commits and stashes. This also applies in raw mode. Export any changes you need before cleanup. New requests wait for cleanup to succeed, then reuse the task ID with a fresh checkout, session and setup environment.

For hooks, install each script with `sudo install -o root -g abiline -m 0640 before-run.sh /etc/abiline/` and set the matching path under `hooks`. Keep scratch files under `.abiline/`. Hooks must leave the rest of the checkout and index unchanged.

Use tag setup for task variables. To pass service variables only to OpenCode, list their names under `agent.passthrough_environment`.

### Task tags

Configure setup, cleanup or both under `task_tags`. Use 1 to 64 lowercase ASCII letters, digits, hyphens or underscores, starting with a letter or digit. Install the commands before [selecting a tag](tasks.md#choose-a-repository-task-tag-or-effort-level).

```yaml
task_tags:
  postgres:
    repositories: [my-org/backend]
    setup: [jai, -C, default, -mstrict, -j, abiline-postgres, -D, /opt/abi/postgres/setup.sh]
    cleanup: [jai, -C, default, -mstrict, -j, abiline-postgres, -D, /opt/abi/postgres/cleanup.sh]
```

List exact code repository paths under `repositories`, even if issues live elsewhere. Matching ignores case. Omit the list to allow all sources. With both providers enabled, qualify each entry: `repositories: [github:my-org/backend, gitlab:example/team/backend]`.

Install [setup.sh](examples/postgres/setup.sh) and [cleanup.sh](examples/postgres/cleanup.sh) as root-owned executables at the paths above. Configure `createdb` and `dropdb` in the tag jail with a login that can create and drop its own test databases. Keep administrator credentials inside that jail.

Each command has the `hooks.timeout_seconds` deadline:

- **Setup** runs once per workspace before `hooks.after_create`. Leave stdout empty or write a JSON object of strings such as `{"DB_NAME":"abi_task_example"}` (256 KiB total, 32 KiB per value). Duplicate names, reserved names, passthrough names and null values fail setup. Failed or interrupted setup blocks further runs until cleanup.
- **Cleanup** runs after active work stops on `task-finish`, closure or idle expiry. With setup configured, cleanup runs only if setup started, even if it failed. A cleanup-only tag runs after any accepted submission, even if the task never ran. Make cleanup safe to repeat and tolerate missing resources and setup output.

`hooks.before_run` is global. There is no tag-specific `before_run` hook.

Keep the tag, repository access and commands available for cleanup and any later requests on the task.

### Non-secret CI settings

By default, any nonempty value from tag setup blocks publication if it appears in outgoing Git content. For ordinary settings that are public across all projects on this server, list their exact variable names in `abiline.yaml`:

```yaml
environment:
  publishable_names: [CI_DATABASE_MODE, NODE_VERSION]
```

Result comments still redact these values. Controller credentials, passthrough variables, unlisted setup variables and literal credential checks still block publication, even if a listed variable has the same value.

Abiline keeps an encrypted record of the API key, configured personal access tokens and passthrough values used for each workspace until cleanup. If you rotate or remove a value, Abiline still checks for its previous value in outgoing changes and redacts it from agent reports. Remove the value from both files and unpublished commit history before retrying.

Abiline also keeps an encrypted record of GitHub App installation tokens for publication checks and feedback redaction across restarts. It removes expired tokens at startup and when obtaining a new token. Abiline never uses stored tokens for authentication.

## Troubleshoot the service

### Debugging

The server writes JSON logs at DEBUG level and above. Follow a task across requests, OpenCode, Git publication and result delivery, or filter by `execution_id` for a single run:

```bash
task=task_REPLACE_ME
sudo journalctl -u abiline.service --no-pager -o cat | jq -Rc --arg task "$task" 'fromjson? | select(.task_id == $task)'
```

Follow OpenCode activity for an issue, PR or MR by its repository and number. The `provider` field identifies `github` or `gitlab`. GitHub targets also retain the `github_issue` and `github_pr` aliases.

```bash
ref='owner/repo#42'
sudo journalctl -fu abiline.service -o cat | jq --unbuffered -Rc --arg ref "$ref" 'fromjson? | select(.session_id != null and (.issue == $ref or .pull_request == $ref))'
```

Each active run logs an `OpenCode heartbeat` every 30 seconds. `elapsed_seconds` measures time since the run started. `quiet_seconds` measures time since the last session event, or since startup if `last_event` is `none`. A long model response or tool call can be quiet even when the run is healthy.

`steps` counts steps started and `tool_calls` counts tools that finished or failed in this execution. `last_tool` is the last tool to report a result. Unknown event and tool names appear as `other`. `OpenCode retry scheduled` reports the attempt and next retry time, and `OpenCode waiting for background jobs` reports the job count as soon as OpenCode announces the wait.

Look for `request rejected` at WARN level. The `error` field contains the reason returned to `abi-cli`. Match `request_id` to the Actions log. Repeated HTTP 429 warnings for failed authentication and unmatched routes are limited to one per second. Authenticated requests log every rejection.

If a task uses the wrong repository, tag or effort, look for `ignored task directive` at WARN level. Match `event_id` to the triggering comment and check `prefix` for typos such as `repo:` instead of `abi-repo:`. Abiline logs up to three prefixes per request, each limited to 24 characters and ending at or before the colon.

Look for `publication attempt failed` and `execution finished` at ERROR level. `publication_write` identifies the last authorized write (`push` or `draft`); an empty value means no write was authorized. `workflow_changes` indicates whether the outgoing history touched `.github/workflows/`. Git rejection reasons are classified without logging raw hook output. For API failures, check `github_status` and `github_request_id`.

### OpenCode session

To continue a task over SSH, get the full task ID from `@abi task-status` or the journal. Run these commands on the server as the service account. Exit OpenCode with `/exit` before running the second command.

```bash
sudo -u abiline -H /usr/local/bin/abiline session task_REPLACE_ME
sudo -u abiline -H /usr/local/bin/abiline publish task_REPLACE_ME
```

For shortcuts, add these aliases to your SSH user's `~/.bashrc`:

```bash
alias abi-session='sudo -u abiline -H /usr/local/bin/abiline session'
alias abi-publish='sudo -u abiline -H /usr/local/bin/abiline publish'
```

1. Run `abi-session task_REPLACE_ME` on an idle task. Abiline verifies that OpenCode reports the saved session ID and the task checkout directory. Custom launchers must expose the checkout at the same absolute path. Manual prompts join the same conversation and run without task tag variables, service passthrough variables or hooks. Stay on the task branch and exit with `/exit`. Nothing is pushed automatically.
2. Run `abi-publish task_REPLACE_ME` to publish the outstanding work. Abiline runs `before_publish` and its normal safety checks, commits pending files and pushes the task branch, including local commits with no file changes. It updates the linked PR or MR or opens the first draft for an issue. If the base history diverged before the first push, Abiline stops and preserves your checkout. With no pending files or commits, the command prints `No changes to publish.` and exits successfully without queuing work or extending expiry.

While the session is open, a per-task lock blocks other sessions, new work, manual publication and cleanup. If the controller finds the task due for expiry during the session, it renews the idle timeout. Closing the original thread can still mark the task for cleanup when you exit.

Instead of publishing manually, you can leave your edits and local commits for the [next work request](tasks.md#continue-unfinished-work). Any authorized requester can continue the task. A successful run can publish your changes even if OpenCode makes no further edits. Set aside private experiments before exiting and export any work you need before cleanup.

Publication uses the existing task without running OpenCode again. The command waits up to five minutes for confirmation and prints the published commit SHA. If publication is still pending, it prints the execution ID and exits nonzero. The controller continues processing queued work after a timeout or disconnect. Check `@abi task-status` or the journal before retrying.

Both commands read `/etc/abiline/abiline.yaml` by default. To override it, put `-config /path/to/abiline.yaml` before the task ID. The state directory defaults to `/var/lib/abiline` unless `root_directory` or `STATE_DIRECTORY` is set. `session` reads the configured GitHub and GitLab databases in read-only mode. `publish` uses only the state directory setting to contact the running controller through the owner-only `publish.sock`. The publication client does not need OpenCode on its `PATH`. Neither command needs `credentials.env` or a configured runner socket.

When upgrading, install both `bin/abiline` and the [current launcher](abiline-jai) as in steps 1 and 2, then restart `abiline.service`. The launcher checks `ABILINE_RESUME_ONLY=1` to avoid initializing a new task home for a manual session.

#### Inspect messages and logs without the TUI

Get the session ID from the journal or SQLite. This example uses the GitHub database. For GitLab, substitute the server's `gitlab-<hash>.sqlite` file.

```bash
sudo -u abiline sqlite3 -readonly -header -column /var/lib/abiline/abiline.sqlite '
SELECT id AS task_id, origin_repository, origin_number,
       pull_number, session_id
FROM tasks
ORDER BY created_at DESC
LIMIT 20;
'
```

Use the task ID and session ID from the same row. This works until task cleanup removes the home. Inspect it only when the task is idle. Use the root-installed CLI inside the task jail:

```bash
as_abiline() (
  cd / || exit 1
  sudo -u abiline env -i HOME=/home/abiline PATH=/usr/local/bin:/usr/bin:/bin LANG=C.UTF-8 "$@"
)
task=task_REPLACE_ME
sid=ses_REPLACE_ME
task_agent() { as_abiline jai -C opencode --storage=/home/abiline/.jai -mstrict -D -j "abiline-agent-$task" "$@"; }
```

Session messages:

```bash
task_agent /opt/abiline/bin/opencode session export --standalone "$sid" | jq '.messages' | less
```

Logs:

```bash
task_agent sh -c 'grep -F "$1" "$HOME/.local/share/opencode/log/opencode.log"' sh "$sid" | less
```

### Provider authentication failures

If a result says `OpenCode provider authentication failed`, check the `starting OpenCode` model and the `opencode_status` field in the [journal](#debugging) for the same `execution_id`. A 401 can occur when OpenCode refreshes an expired login or calls the model. Abiline keeps provider messages and response bodies out of the journal and result comment.

With the supplied jai launcher, repair the login where it failed:

- **Existing task:** Open the idle task with `sudo -u abiline -H /usr/local/bin/abiline session TASK_ID`. Use [`/connect`](https://opencode.ai/docs/cli/providers/) to sign in or select a working account for the model's provider. Use only a dedicated account trusted for this repository. Exit with `/exit`. If the failed request is still the latest and safe to repeat, post `@abi task-restart`. If it already made changes, [continue the unfinished work](tasks.md#continue-unfinished-work) with specific instructions. `task-finish` deletes the local workspace and session.
- **New tasks:** Check the `abiline-login` jail with the [standalone probe](testing.md#probe-the-model) using the same model. If authentication fails, use the [step 2 helper](#2-install-opencode-and-the-task-launcher) to sign in again, for example `agent opencode auth login openai --standalone`, then repeat the probe. Existing tasks keep their own credentials.

If the provider rotates single-use OAuth refresh tokens, refreshing one copy can invalidate the others, including the login jail's copy. For repeated failures, consider a dedicated provider API key with a spending limit if the model supports it. API usage may be billed separately from a subscription. Keep credentials on the server and out of issue comments and CI.

### Problems

Follow `sudo journalctl -fu abiline.service`. After editing YAML or credentials, run `sudo systemctl restart abiline.service`. For unit changes, run `sudo systemctl daemon-reload` first.

| Symptom | Check |
|---|---|
| `controller stopped` with `invalid YAML configuration` | Check the `error` field for the file path, reason and line number when the YAML parser provides one. |
| `active` but connection refused just after start | `Type=exec` reports success when the controller starts. It opens the listener after database startup and recovery. Use the retrying probe above and look for `listening` in the current invocation. |
| Startup loop or `NAMESPACE` failure | Check `sudo systemctl cat abiline.service`, the installed binary and `/home/abiline/.jai`. Credentials must be root-only (0600); YAML must be readable by `abiline`. Check the first error in the journal. |
| `startup recovery failed for task` and `Encrypted task data could not be read` | Check that `TASK_ENCRYPTION_KEY` matches the database. Restore the original key from backup and restart. A new random key cannot decrypt existing tasks. |
| `can't cd to /run/user/...` in `ExecStartPre` or jai `move_mount` fails there | Check `loginctl show-user abiline -p Linger -p RuntimePath` and `systemctl status "user-runtime-dir@$(id -u abiline).service"`. Restore lingering with `sudo loginctl enable-linger abiline`. Keep `ProtectHome=read-only` and `ReadWritePaths`; `ProtectHome=yes` hides the required paths. |
| `jai: filesystem error: cannot make canonical path` for `/home/abiline/.config/opencode` | Create the service account's host directory as in step 2. The [profile](opencode.conf) grants read-only access. Run `agent true` to verify jai starts. |
| jai works manually but fails in the unit | Compare `sudo systemctl cat abiline.service` with the [example](abiline.service). `NoNewPrivileges=yes` disables jai's setuid launcher. Check for additional mount or namespace restrictions. |
| `chdir: Permission denied` or Git/hook failure | Check `sudo namei -l /var/lib/abiline-worktrees` and [test the launchers](testing.md#test-all-four-jails). The server accepts an existing absolute, symlink-free directory owned by `abiline` (0700 or 0711). Use 0711 for the example's strict jai parent, 0700 for each task. Changing the parent does not move existing worktrees. |
| A setup or passthrough variable is missing | jai 0.3 filters names including `DATABASE_URL`, `*_TOKEN` and `*_API_KEY` even when Abiline forwards them. `DB_NAME` passes by default. If needed, add `setenv NAME` after `conf .defaults` only in the profile that needs it. `default.conf` is shared by Git, hooks and tag commands. |
| `OpenCode provider authentication failed` or `Request failed: 401` in the session | [Check the task and login jail credentials separately](#provider-authentication-failures). |
| OpenCode fails or reaches a usage limit | Run the [standalone probe](testing.md#test-with-your-existing-opencode-profile) in the service profile. A listed model may still refuse requests. |
| Recovery message missing or work on hold | Use one [abiline.service](abiline.service) on cgroup v2. Check `sudo systemd-cgls --unit abiline.service`. Keep `KillMode=control-group`, `SendSIGKILL=yes`, `Delegate=no`. See [recovery](#recovery) before intervening. |
| `Could not verify the workspace before running the hook` | The hook did not start. Inspect `git status` in the task workspace, resolve any unmerged entries and retry. |
| `hook changed repository files or the workspace could not be verified` | Keep scratch files under `.abiline/`. Hooks must leave other files and the index unchanged. A timeout can also prevent the final Git check and leave `hook_in_progress` set. Check `hooks.timeout_seconds`, verify inactivity and inspect the workspace before reconciling it. |
| Publication blocked | The message identifies the check without quoting paths or matched values. Abiline automatically stages new files. Keep local artifacts under `.abiline/` or exclude them with Git ignore rules. If the message identifies an unpublished commit, [repair the unpublished history](tasks.md#continue-unfinished-work). Short or common task and passthrough values can also trigger secret checks. See [non-secret CI settings](#non-secret-ci-settings). |
| Publication size limit or Git output limit | Pending files and individual outgoing Git objects are limited to 1 MiB each. The combined outgoing objects and the Git bundle each have a 64 MiB limit. Reduce generated content across the unpublished commits. If Git output exceeds 1 MiB, check for large lists of changed or untracked files. A large `git status` listing can also block workspace reuse. |
| Git push rejected | Check the rejection reason and the branch rules. If GitHub reports a workflow permission error after an unrelated workflow update on the base branch, try `@abi continue` on the issue. For intentional workflow edits, check **Workflows** on the GitHub App or PAT. Updating permissions does not retry an already failed execution. See [recovery](#recovery) to retrieve the commit. |

## Recovery

- **Missing receipt:** [Replay the saved submission](github.md#logs-and-recovery) if the state file contains a confirmed task ID. Otherwise rerun the original workflow to recover its reservation before closure or expiry. An unsubmitted reservation runs no tag commands.
- **Interrupted setup:** Check the journal and the tag jail's records for the task ID. The server will not repeat setup in the same workspace. Restore missing commands or repository access before retrying cleanup.
- **Interrupted execution:** After a reboot or verified restart of the same unit, the server marks interrupted runs failed, retries idempotent cleanup and resumes pending publication without rerunning OpenCode. It checks remote commits and PRs or MRs before repeating writes. An uncertain push can hold the branch and delay cleanup. Read-only publication checks stop after five attempts. For an interrupted [auto-merge](tasks.md#auto-merge) request, check the linked PR or MR for the final status.
- **Work on hold:** If the server cannot verify that prior processes stopped, it logs the affected IDs. Pause dispatch, verify inactivity and check GitHub for changes before intervening. Attempts without a recorded boot ID need manual reconciliation even after reboot. Preserve the database, private Git repository and worktree, including unpublished changes.
- **Checkout requires reconciliation:** Abiline requires a clean checkout after a failed stash and once for sessions created before the workspace continuation upgrade. Older versions did not record past credentials or unfinished shelving. Save any local work as described below, restore the recorded checkout and run `abiline publish TASK_ID` while it is clean. `No changes to publish.` confirms the check. A work request on the clean checkout also clears the hold. Review saved work for old credentials before reapplying it.
- **Unpublished work and a moved remote branch:** Try a work request first if the [base advanced before the first push](tasks.md#continue-unfinished-work) or [someone pushed to a linked PR or MR](tasks.md#if-someone-pushes-to-the-same-branch). Abiline imports the verified tip as `refs/abiline/incoming` without replacing the checkout. The `before_run` and `after_run` hooks surround the entire run, including any repair turn. If synchronization is still blocked, use an idle [OpenCode session](#opencode-session) to save local commits under a separate ref and stash outstanding edits, including untracked files. Verify the saved work before restoring the task branch to the `expected_sha` recorded for the task. Leave the checkout clean. The next work request can then synchronize the branch. Mention the saved ref and stash in the request so OpenCode can inspect and reapply the work. Export anything you need to keep past task cleanup.
- **Branch repair checkpoint:** In the task workspace, `refs/abiline/pre-repair/<execution_id>` points to a local snapshot taken before OpenCode reconciles the incoming tip. Verify the commit ID against the result comment. Its first parent is the original local HEAD, its second parent holds the staged files, and the snapshot includes working files and non-ignored untracked files outside `.abiline/`. To reconstruct the edits in a separate clean checkout at the first parent, run `git stash apply --index <checkpoint_sha>` with the checkpoint object available. The snapshot has not passed publication checks. Export any work you need before task cleanup.

### Blocked branch repair

Wait for the task to become idle. Use an [OpenCode session](#opencode-session) to inspect the checkout and preserve local work, including any partial conflict resolutions. After addressing the cause, exit the session and post `@abi continue`.

- **Unresolved conflicts:** Check `git status` and `git ls-files -u`. Resolve the conflicts, stage the intended files and finish any pending Git operation on the task branch. Git cannot create a new checkpoint while the index has unmerged entries.
- **Ignored files:** Check `git status --ignored --untracked-files=all` and `git ls-files --killed --directory`. The latter lists paths Git would remove to restore the index, including directories hidden from status by `assume-unchanged` or `skip-worktree`. Repair stops if incoming changes, pending changes or local commits overlap ignored files or directories, or if a `.gitignore` change could expose files to automatic staging. This includes staged, unstaged and untracked `.gitignore` files in affected directories, plus those marked `assume-unchanged` or `skip-worktree` even if they look clean. Abiline treats a deletion and an addition as a possible directory rename if Git could move another file or ignore rule onto an ignored path. This can stop repair even when Git would leave the file alone. A stash can overwrite an ignored directory that replaced a tracked file. A rebase can overwrite an ignored file even if a later commit stops tracking it. If restoring the previous checkout after a rejected push would expose ignored files, Abiline leaves the candidate checked out and reports its saved ref. Move affected files outside the checkout and verify the saved copies before retrying. If the workspace sets `core.excludesFile`, this applies to all ignored files except those under `.abiline/`.
- **Checkpoint size:** Files the checkpoint needs to stage are limited to 1 MiB each and 64 MiB total per checkpoint. Set aside large local files and exclude generated output. The checkpoint reuses existing commits and the staged tree. Publication still checks outgoing Git objects separately.

### Recover a rejected commit

For a concurrent push, check the result comment first. If it names `refs/abiline/unpublished/<execution_id>`, the user can [retry in the same task](github.md#logs-and-recovery). If the issue branch already existed before the first confirmed push, verify who owns `agent/<task_id>` and preserve any existing work. Abiline will not adopt that branch by name. If a published branch disappeared or diverged before PR linkage, restore its confirmed history before retrying.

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
