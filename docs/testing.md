# Test Abiline locally

Run from the checkout on Linux with Make, Go 1.26 and Git. The integration tests also use `setpriv` from util-linux to simulate a setuid launch without root. The Make targets need no repository tokens, CI runner or running Abiline server.

| Command | What it exercises | Model requests |
|---|---|---|
| `make build` | Build `bin/abiline` and `bin/abi-cli` | None |
| `make lint` | Check formatting and run `go vet` | None |
| `make test` | Run unit and integration tests with local Git and simulated providers | None |
| `make test-jails` | Read-only CLI, task and role isolation, tag commands and cleanup in strict jai | None |
| `make test-live-opencode` | Concurrent sessions and a follow-up with only the `opencode` profile | Three short prompts |
| `make test-live` | All four jails, then the live session tests | Three short prompts |

To run one suite, use `make test-unit` or `make test-integration`. The jail and live tests use [live.yaml](../pkg/runner/testdata/live.yaml). To customize it, set `ABILINE_LIVE_CONFIG` to the absolute path of a copy.

## Test with your existing OpenCode profile

For the service account, keep the `agent` helper from [server installation](server-installation.md#2-install-opencode-and-the-task-launcher). Skip the next block and go straight to the model probe.

For your own profile, install the same root-owned CLI and launcher and configure a dedicated `abiline-login` jail as in server installation. Run this block outside jai with `JAI_MODE` unset. Leave `JAI_CONFIG_DIR` unset for `~/.jai`, or export the absolute directory containing `opencode.conf`. Keep jai storage in that directory. The live tests copy the login jail's provider credentials into disposable task homes.

```sh
agent() (
  dir=$(realpath -e -- "${JAI_CONFIG_DIR:-$HOME/.jai}") || exit 1
  launcher=$(command -v jai) || exit 1
  env -i HOME="$HOME" PATH=/usr/local/bin:/usr/bin:/bin LANG=C.UTF-8 \
    JAI_CONFIG_DIR="$dir" ABILINE_LIVE_VALUE=synthetic-task-value \
    "$launcher" -C opencode --storage="$dir" -mstrict -D -j abiline-login "$@"
)
agent sh -ec 'echo "$JAI_MODE $JAI_JAIL $ABILINE_LIVE_VALUE"; command -v opencode'
agent opencode --version
agent opencode auth list --standalone
agent opencode models --standalone
```

Expect `strict`, `abiline-login`, `synthetic-task-value`, `/opt/abiline/bin/opencode` and OpenCode v2.5.1.

### Probe the model

Replace the example with an available `provider/model` ID. Live calls may incur charges.

```sh
export ABILINE_LIVE_MODEL=openai/gpt-6-luna
printf '%s' 'Reply only OK. Do not use any tools.' |
  agent opencode run --standalone --session "ses_$(openssl rand -hex 16)" \
    --format json --model "$ABILINE_LIVE_MODEL"
```

Look for `text` and `step_finish`, no `error`, and exit status zero. `ABILINE_LIVE_MODEL` applies only to tests. Set `agent.effort_levels.default.model` separately in the [server configuration](abiline.yaml).

For your own profile, test concurrent sessions and a follow-up:

```sh
make test-live-opencode
```

Check for `PASS` and `ok`. Each task must be able to export its own session and unable to export the other's session. The test removes its task homes on exit.

## Test all four jails

Use `opencode.conf` for OpenCode and `default.conf` for Git, hooks and tag commands. Allow the `ABILINE_LIVE_VALUE` and `LIVE_*` test variables. `make test-jails` checks that the CLI and installation directory are read-only and the second task cannot see the first task's home or temporary files. Both tasks must export their own synthetic session and return `Session not found` for the other's ID. The test verifies removal of the task homes, jail files and readiness markers. Run it without model access or use `make test-live` for the full suite:

```sh
make test-jails
make test-live
```

For the [service account](server-installation.md), run the corresponding command from a trusted checkout readable by `abiline`:

```sh
sudo -u abiline -H env ABILINE_LIVE_WORKTREES=/var/lib/abiline-worktrees make test-jails
sudo -u abiline -H env ABILINE_LIVE_WORKTREES=/var/lib/abiline-worktrees \
  ABILINE_LIVE_MODEL="$ABILINE_LIVE_MODEL" make test-live-opencode
sudo -u abiline -H env ABILINE_LIVE_WORKTREES=/var/lib/abiline-worktrees \
  ABILINE_LIVE_MODEL="$ABILINE_LIVE_MODEL" make test-live
```

## Check the installed service

Use a disposable [server](server-installation.md) with fresh state and a test API key. Export `ABI_AGENT_API_KEY` in the test shell. Set `endpoint` to `/tasks/init` for GitHub or `/events` for GitLab.

```sh
endpoint=/tasks/init
sudo systemctl is-enabled abiline.service
sudo systemctl is-active abiline.service
check_service() {
  sudo systemctl show abiline.service -p InvocationID -p ControlGroup -p KillMode -p SendSIGKILL -p Delegate
  curl -i --retry 10 --retry-connrefused --retry-delay 1 -X POST "http://127.0.0.1:8765$endpoint"
  sudo journalctl -b "_SYSTEMD_INVOCATION_ID=$(systemctl show abiline.service -p InvocationID --value)" -n 15 --no-pager
}
check_service
curl -i -H "Authorization: Bearer $ABI_AGENT_API_KEY" -H 'Content-Type: application/json' \
  -d '{}' "http://127.0.0.1:8765$endpoint"
sudo systemctl restart abiline.service
check_service
```

Expect `enabled`, `active`, `KillMode=control-group`, `SendSIGKILL=yes`, `Delegate=no`, HTTP `401` without a key and `400` for the empty request. After restart, check for a new invocation ID, the same control group and another `401`. See [service troubleshooting](server-installation.md#troubleshoot-the-service).

Try a task on [GitHub](github.md#5-try-it) or [GitLab](gitlab.md#try-it). To simulate a lost response, use the [local GitHub fixture](github.md#test-without-github-access).

### Check failure and restart recovery

Use fresh tasks on the disposable installation. Watch `sudo journalctl -fu abiline.service`, record `sudo systemd-cgls --unit abiline.service` during each operation and compare the old PIDs with the new invocation. Check the execution results, remote refs and cleanup markers.

| Test | Expected result |
|---|---|
| Set `agent.timeout_seconds` to 12 and ask the model to run `sleep 30` in the foreground. Confirm `sleep` started. | The agent and its children exit, `after_run` runs and the execution fails without publishing or waiting for a restart. A short `environment.ttl_seconds` also exercises idle cleanup. |
| With the normal timeout, queue a follow-up while the first agent sleeps. Run `sudo systemctl kill --kill-whom=main --signal=KILL abiline.service`. | systemd restarts the controller. The previous processes disappear, the interrupted execution fails and the queued follow-up runs once. |
| Have the fixture record a draft and withhold the response. Kill the main PID as above. | Recovery finds the existing draft and commit. There is one push, one draft and one agent run. |
| Block `before_run`, queue a follow-up, close the issue and finalize. Stop the service, check the cgroup is gone, then start it. Have cleanup fail once and restart again. | Closure cancels the queued request. Cleanup waits for the hook to stop, retries with the saved environment and clears setup on success. |

## Troubleshooting

| Symptom | Check |
|---|---|
| `opencode: no such configuration file` or `ensure_dir` fails | Run outside jai as the profile owner. With jai 0.3, unset an empty `JAI_CONFIG_DIR` and remove trailing slashes from custom paths. |
| `.../tmp/.../.jairc...: No such file or directory` | Reproduced with jai 0.3's optional `script? .jairc` loader. Disable that line in the service user's `.defaults` as in [server installation](server-installation.md#2-install-opencode-and-the-task-launcher). Keep the environment filters. |
| Wrong CLI, missing login or empty variable | Check `command -v opencode` inside the strict jail, the [profile](opencode.conf), `abiline-login` and `setenv NAME` exceptions. The server does not inherit the host's `JAI_CONFIG_DIR`. |
| `chdir` denied, mount error or Git preflight fails | Use local storage supporting id-mapped mounts. Outside the jail's private home and `/tmp`, every parent must be searchable by the jai UID. Point `ABILINE_LIVE_WORKTREES` at the prepared worktree parent, not the state directory or a VM shared folder. |
| `abi-cli: create private state: link ... operation not permitted` | `init` needs hard links before it can reserve a task. Reproduced on `vboxsf`. Use a private directory on local storage, e.g. `ABI_WORKDIR=$(mktemp -d)` and `--state "$ABI_WORKDIR/first.json"`. |
| `provider.no-route` or `Model unavailable` | Run `agent opencode auth list --standalone` and `agent opencode models --standalone` as the jail owner. A model listed on the host may be unavailable in the service profile. Sign in there and repeat the standalone probe. |
| `provider.free-limit` or HTTP `429` | The model list does not guarantee capacity. Check the standalone JSON probe, wait for the provider's retry interval or select an authorized model. `make test-jails` works without quota. |
| Concurrent startup fails on a new home | Run `opencode auth list --standalone` and `opencode models --standalone` inside the jail first. Check that the home is writable and survives the next invocation. |
