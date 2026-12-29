# GitLab dispatch

Create one private dispatch project and add one webhook to each participating project. Only the dispatch project needs a CI file.

## Server

During [server installation](server-installation.md#3-configure-the-server):

1. Choose a [service account](#service-account-recommended) or your own GitLab account. Abiline uses this identity to post comments, push branches and open merge requests. Give it at least **Developer** access to each code project and permission to read and update issues, labels and comments in each tracker.
2. Create a [personal access token](#gitlab-personal-access-token) for that account. Set `GITLAB_TOKEN` in `/etc/abiline/credentials.env`. Keep it and `TASK_ENCRYPTION_KEY` on the server.
3. Add this block to `/etc/abiline/abiline.yaml`. Remove `github` unless you [use both providers](server-installation.md#github-and-gitlab-on-one-server).

```yaml
gitlab:
  url: https://gitlab.example.com
  allowed_usernames: [alice, bob.smith]
  allowed_groups:
    - example/team
    - another-org
```

- Omit `url` for GitLab.com. For Self-Managed, use the HTTPS installation URL including any path prefix, without `/api/v4`.
- Set both allowlists. They ignore case. Put the usernames of people trusted to run code in every allowed project in `allowed_usernames`. Include your own username if you issue commands, even if you own `GITLAB_TOKEN`. A service account needs project access but does not need to be on this list.
- Include tracker and code groups, including `abi-repo` destinations. Keep the dispatch project outside those groups. Use full group paths without wildcards or trailing slashes. `example/team` includes all subgroups but excludes `example/team-tools` and personal projects.
- Set `gitlab.submodules: true` for recursive submodule checkout on new tasks. Use full project paths in [task tag restrictions](server-installation.md#task-tags).

Return to [server configuration](server-installation.md#3-configure-the-server) to finish setup. Restart the service after changing the allowlists. To add a project in an allowed group, grant the account and token access and [add a webhook](#one-webhook-per-project).

Abiline rejects moved projects and replacements at previously used paths.

## Service account (recommended)

A [GitLab service account](https://docs.gitlab.com/user/profile/service_accounts/) gives Abiline its own identity without using a seat. It cannot sign in through the GitLab UI. Manage it from your own account.

1. As a group **Owner**, open the top-level group and select **Settings > Service accounts > Add service account**. On Self-Managed or Dedicated, an administrator may need to enable creation for group owners or create the account. Service accounts are generally available on the Free tier from GitLab 18.11.
2. Enter a name such as `Abiline`, check the generated username and select **Create service account**. A group service account can work across tracker and code projects. A project service account is limited to that one project.
3. In each participating project or group, open **Manage > Members > Invite members**, find the service account by username and grant the [required role](#server). Include `abi-repo` destinations and give it read access to any private submodules. Creating the account alone does not grant these memberships.
4. Back under **Settings > Service accounts**, open the account's **... > Manage access tokens > Generate token**. Enter a name and expiration date, select the `api` scope and click **Generate token**. For a [classic token](#legacy-classic-token), copy the value into `GITLAB_TOKEN` before leaving the page.

The service account uses a personal access token. The dispatch project's [pipeline trigger token](#dispatch-project) is a separate credential.

## GitLab personal access token

For a service account, use **Manage access tokens** as described above. For your own account, select your avatar, then **Edit profile > Access > Personal access tokens > Generate token**. Choose a token type below, set a name and expiration date, and select permissions. Click **Generate token** and copy the value into `GITLAB_TOKEN` before leaving the page.

### Legacy (classic) token

Select **Legacy token** and grant [`api`](https://docs.gitlab.com/security/tokens/access_token_scopes/). For a personal access token, including one issued to a service account, this covers read/write API calls and Git over HTTPS. `write_repository` alone cannot call the API. A classic token covers all projects the account can access, so limit the service account's memberships.

GitLab's fine-grained token enforcement exempts service accounts. If a group enforces fine-grained tokens, use a fine-grained token for your own account. A group or project **access token** is a different credential: its `api` scope does not include Git over HTTPS, so it also needs `write_repository`.

### Fine-grained token

[Fine-grained tokens](https://docs.gitlab.com/auth/tokens/fine_grained_access_tokens/) are generally available from GitLab 19.2. They let you restrict access to specific projects and operations.

- **Personal account:** Select **Generate token > Fine-grained token**. Under **Group and project access**, include the trackers, code repositories, `abi-repo` targets and any private submodules.
- **Service account:** If **Manage access tokens** only offers classic scopes, use the service account's `api` token to authenticate [POST /user/personal_access_tokens](https://docs.gitlab.com/api/user_tokens/#create-a-personal-access-token). Set `granular_scopes` with `selected_memberships` for the projects and `user` for the account. Save the returned token as `GITLAB_TOKEN` and revoke the temporary `api` token.

Grant these permissions under **Add resource permissions** or their API equivalents:

| Tab | Resource | Permissions |
| --- | --- | --- |
| Group and project | Project | Read |
| Group and project | Branch | Read |
| Group and project | Code | Download, Push |
| Group and project | Work Item | Read, Create, Update |
| Group and project | Merge Request | Read, Create, Update |
| User | User | Read |

**Work Item** covers notes and reactions on both issues and merge requests. **Create** lets Abiline post notes and reactions; **Update** lets it correct a reply after a retry. **User > Read** lets Abiline check whether an allowlisted command author is a bot (`GET /users/:id`) and identify its own replies and reactions (`GET /user`). If GitLab rejects a reaction, Abiline logs the note ID as `event_id` and the emoji name, then tries to post the missing emoji in a linked reply.

Removing the bot's `:zzz:` after a successful retry requires **Work Item > Delete**. This permission is optional. If GitLab denies removal, Abiline posts a linked correction instead.

GitLab checks both the account's access and the token's permissions. If a request fails with `insufficient_granular_scope`, check the [REST API permissions](https://docs.gitlab.com/auth/tokens/fine_grained_access_tokens_rest/) for your GitLab version. For clone or push failures, check the [Git permissions](https://docs.gitlab.com/auth/tokens/fine_grained_access_tokens_other/). Use [Try it](#try-it) to verify both the API and Git access.

## Dispatch project

1. Create a private `abiline-dispatch` project. Copy [the pipeline](gitlab/.gitlab-ci.yml) to `.gitlab-ci.yml` on its protected default branch. Restrict changes to trusted maintainers.
2. Under **Settings > CI/CD > Variables**, set [**Minimum role to use pipeline variables**](https://docs.gitlab.com/ci/variables/#restrict-pipeline-variables) to **No one allowed**. This blocks per-run overrides such as `variables[ABI_SERVER_URL]`. You can still edit project variables. GitLab supplies [TRIGGER_PAYLOAD](https://docs.gitlab.com/ci/triggers/#access-webhook-payload) automatically.
3. Register a protected, project-specific self-hosted runner tagged `abi`. Disable untagged jobs. Use a separate OS account from the server. For Docker, follow the [mount instructions](#docker-executor-on-the-abiline-host). On a shell runner, install the CLI from the same checkout as the server:

   ```sh
   make build
   sudo install -m 0755 bin/abi-cli /usr/local/bin/
   ```

4. Under **Settings > CI/CD > Variables**, select **Add variable** for each entry below. Select [**Protect variable**](https://docs.gitlab.com/ci/variables/#protect-a-cicd-variable) to make it available only on protected branches or tags.
5. Create a [pipeline trigger token](https://docs.gitlab.com/ci/triggers/#create-a-pipeline-trigger-token) with a trusted account allowed to run pipelines on the protected branch. Keep it private.

| Variable | Value |
|---|---|
| `ABI_AGENT_API_KEY` | Copy from `/etc/abiline/credentials.env`. Set **Visibility** to **Masked** or **Masked and hidden**. |
| `ABI_SERVER_URL` | For Docker, `unix:///run/abiline/abiline.sock`. For a remote server, use HTTPS. For a shell runner on the server host, omit to use `http://127.0.0.1:8765`. |

**Leave `ABI_BOT_LOGIN` unset** for both service and personal accounts. Abiline ignores this variable. The mention name (`@abi` by default) is independent of the token owner's username. If you changed `control_bot`, pass the same name to `abi-cli gitlab --bot NAME`. Keep job logs private. Do not print or archive the payload.

### Docker executor on the Abiline host

Use the server's [Unix socket](server-installation.md#unix-socket) with Docker's default networking. Install the matching CLI on the Docker host:

```sh
make build
sudo install -m 0755 bin/abi-cli /usr/local/bin/
```

Enable and verify the socket on the host. Add both mounts to `[runners.docker]` in `/etc/gitlab-runner/config.toml`, keeping existing volumes. For a containerized runner, edit its mounted configuration. Use source paths on the Docker daemon host.

```toml
[runners.docker]
  volumes = [
    "/cache",
    "/usr/local/bin/abi-cli:/usr/local/bin/abi-cli:ro",
    "/run/abiline:/run/abiline:ro"
  ]
```

Mount the directory, not the socket file, so a new job sees the socket after a server restart. Do not mount `/var/lib/abiline` or `/etc/abiline`. If Docker remaps user IDs, follow [Docker user namespace remapping](#docker-user-namespace-remapping). Otherwise, for non-root jobs, run `id -g abiline` on the host and add `group_add = ["1234"]` under `[runners.docker]`, replacing `1234` with that numeric GID.

Set the dispatch project's protected `ABI_SERVER_URL` to `unix:///run/abiline/abiline.sock` (three slashes) and keep `ABI_AGENT_API_KEY` set. Retry the job. The [pipeline](gitlab/.gitlab-ci.yml) needs no changes.

If the job fails, run `id`, `command -v abi-cli` and `ls -ldn /run/abiline /run/abiline/abiline.sock` in the job. If the image includes curl, `curl --unix-socket /run/abiline/abiline.sock -i -X POST http://localhost/events` should return `401` without a key. If the CLI says the URL must be HTTPS or loopback HTTP, the job is still using an older binary.

### Docker user namespace remapping

If the job runs as root but sees `/run/abiline` owned by `65534:65534` and gets `Permission denied`, Docker may be mapping container IDs to different host IDs. Adding the host GID to `group_add` does not give the job that host group. Remove the `group_add` entry for Abiline and keep both read-only mounts.

You can test the permissions on the host before upgrading. This lets any local user who can reach the socket connect. The API still requires `ABI_AGENT_API_KEY`. Other users can traverse the directory by name but cannot list or modify it.

```sh
sudo chmod 0751 /run/abiline
sudo chmod 0662 /run/abiline/abiline.sock
```

Retry the job. To persist these permissions across service restarts, install the updated `abiline` server and update the existing `network:` block in `/etc/abiline/abiline.yaml`:

```yaml
network:
  unix_socket: /run/abiline/abiline.sock
  unix_socket_allow_others: true
```

Run `sudo systemctl edit abiline.service` and set:

```ini
[Service]
RuntimeDirectoryMode=0751
```

Restart the service and check the new permissions:

```sh
sudo systemctl daemon-reload
sudo systemctl restart abiline.service
sudo stat -c '%a %n' /run/abiline /run/abiline/abiline.sock
```

Expect `751` for the directory and `662` for the socket. Retry the job in a new container. The IDs can still appear as `65534:65534`.

## One webhook per project

In each participating project, open **Settings > Webhooks** and add a [pipeline trigger URL](https://docs.gitlab.com/ci/triggers/#use-a-webhook). Replace `123` with the **dispatch** project ID, `main` with its default branch and `TOKEN` with the trigger token:

```text
https://gitlab.example.com/api/v4/projects/123/ref/main/trigger/pipeline?token=TOKEN
```

Enable **Comments**, **Issues** (or **Work item** events for issues) and **Merge request** events on that one webhook. Keep SSL verification enabled and use the standard JSON payload. Leave push, pipeline and confidential events disabled. Do not install the webhook on the dispatcher. On Self-Managed, the instance must allow outbound webhooks to the trigger URL.

## Try it

1. As an allowed user, open an issue with the following description, substituting a code project in an allowed group. Omit `abi-repo` to work in the issue project.

   ```text
   @abi task-start
   Add a short usage example to the README.
   abi-repo: example/team/backend
   abi-effort: easy
   ```

2. Check the dispatch pipeline and the issue for an eyes reaction, progress label and result. If there are changes, follow the link to the draft MR. Retry the original dispatch job to verify it does not queue a second execution.
3. Leave an unresolved diff comment. A direct `@abi` mention on a diff gets `:eyes:` and `:zzz:` but does not start work. Post `@abi Address the review feedback.` as a **new top-level MR comment**. On GitLab 19.7+ with [GraphQL access](#troubleshooting), you can also put the command in the review summary when submitting your review. For large discussions or diffs, include essential details in the request.
4. Check progress with `@abi task-status`. Before merging, check that GitLab lists the original issue as closing on merge. Closing the issue triggers [cleanup](tasks.md#cleanup-and-resuming-work). If the issue stays open, [check automatic issue closing](#the-issue-stays-open-after-merge).

## Schedule a recurring issue

1. Put the [recurring request](tasks.md#recurring-issues) and `abi-keep-open: true` in the description of an existing open issue.
2. In the private dispatch project, use [scheduled.yml](gitlab/scheduled.yml) as `.gitlab-ci.yml`. It handles both webhooks and schedules. In `abi-cli run --project-id 123 --issue 42`, replace `123` with the **issue project's** numeric ID and `42` with the issue number in that project.
3. Under **Build > Pipeline schedules**, create a [schedule](https://docs.gitlab.com/ci/pipelines/schedules/) targeting the protected default branch. For example, use `17 6 * * 1` and UTC for Mondays at 06:17. Select **Run** to try it now.

The job uses the existing protected `ABI_AGENT_API_KEY` and `CI_PIPELINE_ID`. If the job runs in the issue project itself, `abi-cli run --issue 42` defaults to `CI_PROJECT_ID`. The server checks `gitlab.allowed_groups` and `gitlab.allowed_usernames`. It verifies the description and its editor through the [description widget](https://docs.gitlab.com/api/graphql/reference/objects/#workitemwidgetdescription) for every new run, so the server token needs GraphQL read access to that work item.

For [auto-merge](tasks.md#auto-merge), use `abi-cli run --project-id 123 --issue 42 --auto-merge`. Use a GitLab version that supports [`auto_merge` in the merge API](https://docs.gitlab.com/api/merge_requests/#merge-a-merge-request). Give the server account permission to merge into the target branch and grant **Merge Request > Merge** on fine-grained tokens. Configure a [pipeline for each MR](https://docs.gitlab.com/user/project/merge_requests/auto_merge/) in the code project and enable **Pipelines must succeed**. The dispatch pipeline only submits the request.

## Troubleshooting

GitLab can start a pipeline for Abiline's own replies. The CLI forwards potential commands by project, target and event ID. The server ignores its own comments using stored note IDs and invisible HTML markers, including when a webhook arrives before the create response. An ignored event returns `204 No Content` without a reaction or reply. If your own command gets no response, check `gitlab.allowed_usernames` and the mention name.

Opening commands and ordinary comment commands require matching GitLab creation and update timestamps. When the [Issues REST API](https://docs.gitlab.com/api/issues/#retrieve-a-project-issue) returns `lock_version` (GitLab 19.7+), Abiline also requires it to be zero for opening commands. This catches title and description edits even if a project owner restores `updated_at`. Without `lock_version`, the timestamp check alone cannot detect those edits. You can still post a new `@abi ...` comment on an edited issue.

GitLab can give a review summary the creation time of the review and a later update time even if nobody edited it. For a top-level MR comment with those timestamps, Abiline checks the [GraphQL note](https://docs.gitlab.com/api/graphql/reference/objects/#note) using the server token. The note ID, author and text must match the REST response, `reviewId` must identify a review and `lastEditedBy` must be `null`. This requires GitLab's experimental `reviewId` field (19.7+) and GraphQL read access to the note and users.

If the job reports an edited comment or Abiline cannot verify the review summary, post the command as a new top-level MR comment. If it reports `GitLab returned 404`, check that the target and note still exist and that the server token can read them.

Confidential issues, internal notes, fork MRs and direct diff-thread commands are unsupported. Abiline does not group formal reviews, reply in threads or resolve discussions.

Adding a progress label triggers another issue webhook. Its `object_attributes.action` is `update` even when `state` is `opened` and the description still contains `@abi task-start`. The CLI skips that update. Check the original `open` job for `POST /events -> 202 Accepted`.

Webhook success confirms pipeline creation only. If work does not start, check the dispatch job, then the service log using the CLI's request ID. For `event=issue_comment`, match the logged `id` to `object_attributes.id` in the webhook to identify the exact note. Irrelevant events finish successfully without contacting Abiline. For transient failures, retry the original job. The server deduplicates work by project and event identity and checks current state before finalizing.

### The issue stays open after merge

GitLab handles [automatic issue closing](https://docs.gitlab.com/user/project/issues/managing_issues/#closing-issues-automatically). Abiline writes `Closes #42` for an issue in the same project or `Closes example/team/tracker#42` for an issue in another project. The MR webhook does not close the issue. [Recurring issues](tasks.md#recurring-issues) use `Related to` to stay open.

1. Check that the MR targets the **code project's default branch**.
2. Before merging, check the MR widget for [issues that close on merge](https://docs.gitlab.com/api/merge_requests/#list-issues-that-close-on-merge). For MR `!17`, you can also run [`glab mr issues 17`](https://docs.gitlab.com/cli/mr/issues/) in the code repository. If the issue is missing, check the project path and issue number. On Self-Managed, also check for a [custom closing pattern](https://docs.gitlab.com/administration/issue_closing_pattern/).
3. If GitLab lists the issue but leaves it open, check **Settings > Repository > Branch defaults > Auto-close referenced issues on default branch** in the **issue project**. The account merging the MR must have permission to close the issue there.

For an already merged MR, close the issue manually to trigger cleanup. To clean up while leaving the issue open, post `@abi task-finish`.
