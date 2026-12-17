# Test Abiline locally

Run from the checkout on Linux with Make, Go 1.26 and Git. None of the Make targets below needs a GitHub token, CI runner or running Abiline server.

| Command | What it exercises | Model requests |
|---|---|---|
| `make lint` | Checks formatting in `cmd/` and `pkg/` and runs `go vet` including integration and live test code | None |
| `make test` | Unit and integration suites, real SQLite and local Git, simulated GitHub and OpenCode | None |
| `make test-jails` | OpenCode binary, workspace Git, hook, tag setup and cleanup in strict jai | None |
| `make test-live-opencode` | Concurrent sessions and a follow-up with only the `opencode` profile | Three short prompts |
| `make test-live` | All four jails, then the live session tests | Three short prompts |

`make build` builds `bin/abiline` and `bin/abi-cli`. `make test` runs `make test-unit` and `make test-integration`. The other targets use [live.yaml](../pkg/runner/testdata/live.yaml), independent of the [server YAML](abiline.yaml). To change the commands, set `ABILINE_LIVE_CONFIG` to the absolute path of a copy.

## Test with your existing OpenCode profile

For the installed service account, use the `agent` helper from [server installation step 2](server-installation.md#2-install-opencode-inside-jai) for the standalone request below and the [service account Make commands](#test-all-four-jails) for the suites.

For your own profile, run this block in a host terminal with `JAI_MODE` unset. Keep your jail name and storage location to preserve your login. Leave `JAI_CONFIG_DIR` unset for `~/.jai`, or export the absolute directory containing `opencode.conf`.

```sh
agent() (
  dir=$(realpath -e -- "${JAI_CONFIG_DIR:-$HOME/.jai}") || exit 1
  launcher=$(command -v jai) || exit 1
  env -i HOME="$HOME" PATH=/usr/local/bin:/usr/bin:/bin LANG=C.UTF-8 \
    JAI_CONFIG_DIR="$dir" ABILINE_LIVE_VALUE=synthetic-task-value \
    "$launcher" -C opencode -mstrict -D "$@"
)
agent sh -ec 'echo "$JAI_MODE $JAI_JAIL $ABILINE_LIVE_VALUE"; command -v opencode'
agent opencode --version
agent opencode auth list --standalone
agent opencode models --standalone
```

Expect `strict`, your jail name, `synthetic-task-value` and v2.5.1 (v2.5.0 is also accepted). Initialize a fresh home with these commands before concurrent runs. A free model can be listed with no authenticated integrations. Check actual availability with one synthetic request before running the suite:

```sh
export ABILINE_LIVE_MODEL=openai/gpt-6-luna
printf '%s' 'Reply only OK. Do not use any tools.' |
  agent opencode run --standalone --session "ses_$(openssl rand -hex 16)" \
    --format json --model "$ABILINE_LIVE_MODEL"
```

Look for `text` and `step_finish`, no `error`, and exit status zero. The example requires OpenAI access in the jail. For another authorized model, substitute its exact `provider/model` ID before the probe. Live calls may incur charges. `ABILINE_LIVE_MODEL` selects the test model only; set `agent.effort_levels.default.model` separately in the installed YAML.

```sh
make test-live-opencode
```

This uses host Git to create two disposable repositories. Abiline sends prompts on stdin to `opencode run --standalone`, checks the caller-generated session IDs and nonempty replies, continues one session and exports both to check history separation. The suite also expects rejection of a nonexistent model and kills a sleeping launcher on a five-second deadline. Look for `PASS` and `ok`. The synthetic sessions remain in the private home.

## Test all four jails

Only OpenCode needs a custom `.conf`. The supplied commands use `default.conf` and `-j` to give Git, hooks and tag commands their own private homes. Check the profiles grant no parent directories. The test scripts need `ABILINE_LIVE_VALUE` and the `LIVE_*` probe variables. `make test-jails` works without `ABILINE_LIVE_MODEL`.

```sh
make test-jails
make test-live
```

For the [installed account](server-installation.md), run these **instead** from a trusted checkout readable by `abiline`. Pass the model from the successful probe explicitly through `sudo`. The first command checks isolation without a model request. The next two run the single-profile and full suites respectively, using the service's worktree parent:

```sh
sudo -u abiline -H env ABILINE_LIVE_WORKTREES=/var/lib/abiline-worktrees make test-jails
sudo -u abiline -H env ABILINE_LIVE_WORKTREES=/var/lib/abiline-worktrees \
  ABILINE_LIVE_MODEL="$ABILINE_LIVE_MODEL" make test-live-opencode
sudo -u abiline -H env ABILINE_LIVE_WORKTREES=/var/lib/abiline-worktrees \
  ABILINE_LIVE_MODEL="$ABILINE_LIVE_MODEL" make test-live
```

The `Jails` subtest probes strict mode through workspace Git, supplies a hook on stdin, checks its `.abiline/` scratch file and runs tag setup and cleanup from `/` with `-D`. It checks task ID delivery, setup output, controller and sibling isolation and that Git, hooks and cleanup cannot read a marker in the agent home. It removes only its disposable workspaces. `make test-live` requires `Jails` to pass before sending prompts.

## Check the installed service without GitHub

Use a disposable installation with fresh state. Follow [server installation](server-installation.md) with a dummy nonempty `GITHUB_PAT` and a test-only API key. Keep the normal random encryption key. With `ABI_AGENT_API_KEY` exported in the test client shell, run from the Abiline checkout:

```sh
sudo systemctl is-enabled abiline.service
sudo systemctl is-active abiline.service
check_service() {
  sudo systemctl show abiline.service -p InvocationID -p ControlGroup -p KillMode -p SendSIGKILL -p Delegate
  curl -i --retry 10 --retry-connrefused --retry-delay 1 -X POST http://127.0.0.1:8765/tasks/init
  sudo journalctl -b "_SYSTEMD_INVOCATION_ID=$(systemctl show abiline.service -p InvocationID --value)" -n 15 --no-pager
}
check_service
curl -i -H "Authorization: Bearer $ABI_AGENT_API_KEY" -H 'Content-Type: application/json' \
  -d '{}' http://127.0.0.1:8765/tasks/init
(
  set -eu
  export ABI_SERVER_URL=http://127.0.0.1:8765
  export GITHUB_EVENT_NAME=issues
  GITHUB_EVENT_PATH=$(mktemp)
  export GITHUB_EVENT_PATH
  trap 'rm -f -- "$GITHUB_EVENT_PATH"' EXIT
  echo '{"action":"closed","repository":{"full_name":"local/fixture"},"issue":{"number":999}}' > "$GITHUB_EVENT_PATH"
  ./bin/abi-cli finalize
)
sudo systemctl restart abiline.service
check_service
```

Expect `enabled`, `active`, `KillMode=control-group`, `SendSIGKILL=yes`, `Delegate=no`, and HTTP `401`, `400` and `204`. The closure is for an untracked issue. No job is queued. After restart expect a new invocation ID, the same control group and another `401`. Both invocations should log `systemd restart recovery enabled` and `listening`. See [service troubleshooting](server-installation.md#troubleshoot-the-service).

## Run a task through the installed service

`abi-cli init` reads GitHub discussion data and the server independently verifies the event. Invented IDs and a local Git directory alone cannot queue a task. For a real repository follow [client installation](client-installation.md). For an isolated server rehearsal use a disposable VM with a local REST fixture and Git remote as described below.

Supply a test fixture for `api.github.com` and `github.com` over HTTPS on loopback. See the [integration tests](../pkg/server/flow_test.go) for sample REST responses. Use a private test CA and scope the hosts file and CA bundle to the controller and client units with `BindReadOnlyPaths=`. Include the normal system CAs so OpenCode can still reach its provider. Check both names resolve to loopback inside each unit. Serve Git fetch and push with `git http-backend` against a disposable bare repository with `http.receivepack=true`. Match the owner and repository case-insensitively: Abiline lowercases them, including in the Git URL. Use dummy tokens for both `ABI_GH_TOKEN` and `GITHUB_PAT`.

1. Use a tracked `README` containing `Original`. In the [server YAML](abiline.yaml), select the probed model, allow the fixture author and enable all four hook paths. Use readable shell scripts that append their phase to `.abiline/hooks` after `mkdir -p .abiline`. Configure a `fixture` tag for the source repository and restart. Have setup emit `{"FIXTURE_VALUE":"synthetic-task-value"}` and cleanup check the saved value and write an idempotent marker in its own home.
2. In a private directory on local storage, run `abi-cli init --tag fixture --state first.json` with an issue comment event such as `@abi Replace Original with Abiline in README. Do not commit.` Use the [client environment](github-workflows.md#dispatch-a-command) and the test server's `ABI_AGENT_API_KEY`. Submit with `abi-cli submit --state first.json`. Expect `200`, `created=true`, then `202`. Replay the submission and compare execution IDs.
3. Check `after_create`, `before_run`, `after_run`, `before_publish` in order. Verify the pushed commit changes only `README`, a draft is recorded and the result and `abi: finished` label are delivered. A `202` alone proves only queue acceptance.
4. Restart the service, use a new event ID and state file, omit `--tag` and ask which word was inserted without using tools. Return an empty discussion to the CLI so the answer can only come from the session. Expect the same task, tag and session, `created=false`, a new execution, the remembered word, and only `before_run` and `after_run`.
5. Mark the issue closed and run `abi-cli finalize` with the closure event. Expect `202`. Check cleanup ran once, even after a duplicate closure, and setup data was cleared. The worktree and session are retained.

### Check failure and restart recovery

Use fresh tasks on the disposable installation. Watch `sudo journalctl -fu abiline.service`, record `sudo systemd-cgls --unit abiline.service` during each operation and compare the old PIDs with the new invocation. Check the execution results, remote refs and cleanup markers.

| Test | Expected result |
|---|---|
| Set `agent.timeout_seconds` to 12 and ask the model to run `sleep 30` in the foreground. Confirm `sleep` started. | The agent and its children exit, `after_run` runs and the execution fails without publishing or waiting for a restart. A short `environment.ttl_seconds` also exercises idle cleanup. |
| With the normal timeout, queue a follow-up while the first agent sleeps. Run `sudo systemctl kill --kill-whom=main --signal=KILL abiline.service`. | systemd restarts the controller. The previous processes disappear, the interrupted execution fails and the queued follow-up runs once. |
| Have the fixture record a draft and withhold the response. Kill the main PID as above. | Recovery finds the existing draft and commit. There is one push, one draft and one agent run. |
| Block `before_run`, queue a follow-up, close the issue and finalize. Stop the service, check the cgroup is gone, then start it. Have cleanup fail once and restart again. | Closure cancels the queued request. Cleanup waits for the hook to stop, retries with the saved environment and clears setup on success. |

### Server rehearsal results

Tested on Ubuntu 24.04, systemd 255, cgroup v2, ext4, jai 0.3 and OpenCode v2.5.1 installed from the v2 installer. The normal server and CLI binaries used the loopback fixture described above. No real GitHub API, PAT or Actions workflow was tested.

Both live suites and the installed service passed with `openai/gpt-6-luna`. The service published edits with only OpenCode jailed and with all four jails enabled. The full setup also passed submission replay, session recall after restart, a second push from a linked PR comment, a rejecting publication hook, duplicate closure and the recovery checks above. The example CPU, memory and swap limits were exercised under systemd.

The [PostgreSQL tag scripts](server-installation.md#task-tags) were tested separately against PostgreSQL 16.16. Setup created two task databases. Cleanup selected the right database by task ID even with the other task's `DB_NAME`, and repeated cleanup succeeded without setup output.

## Troubleshooting

| Symptom | Check |
|---|---|
| `opencode: no such configuration file` or `ensure_dir` fails | Run outside jai as the profile owner. With jai 0.3, unset an empty `JAI_CONFIG_DIR` and remove trailing slashes from custom paths. |
| `.../tmp/.../.jairc...: No such file or directory` | Reproduced with jai 0.3's optional `script? .jairc` loader. Disable that line in the service user's `.defaults` as in [server installation](server-installation.md#2-install-opencode-inside-jai). Keep the environment filters. |
| Wrong CLI, missing login or empty variable | Check `command -v opencode` inside the strict jail. Put `setenv PATH=${HOME}/.opencode/bin:${PATH}` after `conf .defaults`. Check the jail name, storage and `setenv NAME` exceptions. The server does not inherit the host's `JAI_CONFIG_DIR`. |
| `chdir` denied, mount error or Git preflight fails | Use local storage supporting id-mapped mounts. Outside the jail's private home and `/tmp`, every parent must be searchable by the jai UID. Point `ABILINE_LIVE_WORKTREES` at the prepared worktree parent, not the state directory or a VM shared folder. |
| `abi-cli: create private state: link ... operation not permitted` | `init` needs hard links before it can reserve a task. Reproduced on `vboxsf`. Use a private directory on local storage, e.g. `ABI_WORKDIR=$(mktemp -d)` and `--state "$ABI_WORKDIR/first.json"`. |
| `provider.no-route` or `Model unavailable` | Run `agent opencode auth list --standalone` and `agent opencode models --standalone` as the jail owner. A model listed on the host may be unavailable in the service profile. Sign in there and repeat the standalone probe. |
| `provider.free-limit` or HTTP `429` | The model list does not guarantee capacity. Check the standalone JSON probe, wait for the provider's retry interval or select an authorized model. `make test-jails` works without quota. |
| Concurrent startup fails on a new home | Run `opencode auth list --standalone` and `opencode models --standalone` inside the jail first. Check that the home is writable and survives the next invocation. |
