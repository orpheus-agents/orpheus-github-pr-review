# Configure GitHub PR review

Use a dedicated GitHub user with **Write** access to the repositories you want to review.
The token needs access to those repositories and **Pull requests: Read and write** for
publication. GitHub determines which repositories the token can access.

Set the connector environment:

| Setting | Value |
| --- | --- |
| `GITHUB_TOKEN` | The reviewer user's token |
| `GITHUB_REPOSITORIES` | Optional comma-separated `owner/repo` names. Leave empty to discover all writable repositories the token can access. |
| `ORPHEUS_BASE_URL` | Orpheus API base URL |
| `ORPHEUS_API_KEY` | Orpheus API key |
| `ORPHEUS_WEB_BASE_URL` | Public Orpheus URL for session links. Defaults to the API base URL. |
| `WORKFLOWS_DIR` | Directory of Markdown workflows. Defaults to `workflows`. |
| `POLL_INTERVAL_SECONDS` | Poll interval. Defaults to 30 seconds. |
| `MAX_CONCURRENT_REVIEWS` | Maximum number of active reviews. Defaults to 4. |

Run one connector process per Orpheus instance and reviewer identity.
Upgrade Orpheus to v0.28.0 or later before updating the connector. If the core
still uses `[services.*]` in TOML, follow the
[service migration guide](https://github.com/orpheus-agents/orpheus/blob/v0.27.0/docs/services.md#upgrading).
The API and worker reject those sections at startup.

Before watching for reviews or recovering existing work, the connector checks
every workflow, including repository-specific rules. The profile, its account and the
sandbox template must be active. The template must support the profile's harness.
Each distinct pair is checked once per pass, with up to four concurrent requests
and a 1 MiB limit per decoded catalog response. HTTP_TIMEOUT_SECONDS bounds the
entire pass. Retries rotate the starting batch. After a permanent error,
the remaining checks share the time left to collect more diagnostics. Increase it for large workflow sets.
The connector reports all confirmed invalid selections together and exits
with status 1. A timed-out lookup cannot establish compatibility. Check the
reported workflow again after the catalog recovers.
During a temporary outage it retries after five seconds. SIGTERM interrupts
the wait.

Active review recovery excludes agent instructions, hook settings and final
messages from each session list page. It reads each latest run separately.

Run the connector as a binary or use Docker. For Docker, take the
[Compose example](../examples/compose.yaml) from a release tag after its
[image](https://hub.docker.com/r/retailcrm/orpheus-github-pr-review/tags)
has been published. Mount the workflow directory read-only.

## Sandbox

Configure the selected Orpheus template with Git, GitHub CLI, Python 3, base64, gzip and sha256sum.
Give the sandbox a separate fine-grained token with **Contents: Read-only** and **Pull requests:
Read-only** for the target repositories. Configure the Git HTTPS credential helper and `gh` to
use that credential. The connector reads the diff from GitHub and checks that the sandbox sees
the same bytes and head SHA. Fork pull requests use the target repository's
`refs/pull/<number>/head` ref.

## Workflows

A workflow is a Markdown file with YAML front matter. The body contains the agent's review
instructions. Use [the default example](../examples/workflows/default.md) for all repositories in
scope. To give specific repositories their own instructions, set
[`repositories`](../examples/workflows/projects.md) to their `owner/repo` names.
The connector matches the base repository case-insensitively. One optional workflow without
`repositories` applies to the remaining repositories. If a repository changes owner or name,
update the list.

| Field | Purpose |
| --- | --- |
| `id` | Stable workflow identifier |
| `repositories` | Optional list of repository names, such as `[team/api, team/web]` |
| `profile`, `model` | Orpheus profile and optional model override |
| `sandbox_template` | Orpheus sandbox template |
| `services` | Explicit sandbox service codes, such as `[github]` |
| `git_clone_filter` | Optional. Only `"blob:none"` is valid. Omit for a new full clone. |
| `language` | Optional language for agent-authored reviews and hook failure reasons, such as `en` |
| `notes.success`, `notes.fail` | Optional Markdown templates for visible outcomes |

The success template can include `{{ .FindingsCount }}`. In the failure template,
`{{ .Reason }}` gives the public Orpheus error or a safe description of the connector failure.
A template can opt into a session link with `{{ .SessionURL }}` when available.

For large repositories, set `git_clone_filter: "blob:none"` in the workflow.
Git fetches the commit history and trees first. The hook checks out all files at
the pinned head and reads the local three-dot diff before the agent starts.
The agent still reviews the GitHub API patch verified against its pinned digest.
Keep HTTPS access to GitHub available throughout the review for commands such
as `git blame` that need older file contents.

A server that ignores the filter sends a full copy. An existing checkout retains
its clone mode. Before switching HEAD, the hook checks for tracked changes,
`assume-unchanged` entries and `skip-worktree` flags outside sparse checkout.
After expanding a sparse checkout, it checks that tracked files are clean
and visible. Use a fresh workspace if you need to keep local edits.

Compare total preparation time for the same PR revision in separate
empty workspaces. Extra requests can slow down small repositories.

During checkout, each `git clone` or `git fetch` gets up to three attempts within the
original hook timeout. With the filter enabled, checkout and local diff preparation
use the same retry policy. The hook waits 2 seconds and then 5 seconds for transient
DNS, connection, timeout, interrupted transfer and service availability errors
(exit codes 10, 11, 15, 16, 17). A failed clone can only restart in an empty directory.
A permanent error stops retries immediately. The last attempt determines the failure
reason. Retries never restart the review agent.

For hook failures, the connector reports the cause when it can identify it safely.
Examples include a Git access denial, a changed PR head and unfinished checks.
Script exit codes have specific meanings only when the saved workflow ID and
revision match the active workflow. Otherwise the message gives the stage
and exit code when available. Conflicting Git diagnostics, including distinct
HTTP error statuses with the same meaning, also use this fallback. The reason
never includes command output or links.

Hook reasons use the current workflow language. `Russian`, `ru` and `ru-*`
select Russian regardless of case. All other values and missing workflow
matches select English. When recovering a session, the connector keeps the
original note template even if the workflow language has changed.

## Request a review

Choose the technical user under **Reviewers** on an open pull request. You can also use
`gh pr edit PR_NUMBER --repo OWNER/REPO --add-reviewer BOT_LOGIN`. The connector searches for
personal requests and verifies the assignment directly before starting a single-run review.
GitHub Search can take time to reflect a new request.
Granting repository access to the reviewer makes that repository eligible on a later poll.

The connector checks active sessions directly, including when a request disappears from GitHub
Search. If publication was interrupted after a session finished and the request was removed,
the next request on that pull request triggers a check for the connector's previous draft.

The result appears as a GitHub review with comments and optional inline findings. GitHub clears
the request for the technical user when the review is submitted. Request review again to start a
new run. A change to the pinned diff while the run is active cancels that run and prompts a
new request.

### Incomplete reviews

If the agent reviewed the pinned diff but could not finish a required check, the review
includes a warning, the confirmed finding count and up to ten unfinished checks. The warning
reports how many more checks remain. When space is tight, the connector keeps the findings
and lists only the descriptions that fit in full. Empty or invalid text gets a generic
explanation. The packing hook must still be able to read each artifact.

The warning and fallback use the saved workflow language. Values `ru`, `ru-*`
and `Russian` select Russian, regardless of case. Other values select English. The agent
writes the summaries in the configured language.

An incomplete review can contain zero findings. It uses neither note template, omits
recommendations and leaves earlier discussions open. Address the obstacles and request
another review. A failed run or a diff that could not be reviewed still produces an error.
