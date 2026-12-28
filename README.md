# easy-agent-github-res

GitHub repository **resource service** for easy-agent (ARP v1 over NATS): repositories,
branches, tags, pull requests, reviews, actions and watchable events with three
roles — **maintainer** (30), **developer** (20), **watcher** (10).

Resource types:
- `github.repo/<owner>/<repo>` — repository (role maintainer|developer|watcher; `#<scope>` for per-agent role bindings)
- `github.branch/<owner>/<repo>/<branch>` — branch resource (granted to its creator)
- `github.pr/<owner>/<repo>/<number>` — pull-request resource (granted to its opener)

Methods: `get_repo`, `list_protected_branches`, `list_tags`, `list_branches`, `get_branch`,
`read_file`, `list_prs`, `get_pr`, `list_pr_comments`, `list_action_runs`, `get_action_run`,
`create_branch`, `push_commits`, `delete_branch`, `open_pr`, `update_pr`, `comment_pr`,
`close_pr`, `review_pr`, `merge_pr`, `create_tag`, `delete_tag`, `run_action`,
`cancel_action`, `watch_add`, `watch_remove`, `watch_clear`, `watch_list`.

Events: `branch_created`, `branch_deleted`, `pr_opened`, `pr_updated`, `pr_commented`,
`pr_reviewed`, `pr_closed`, `pr_merged`, `tag_created`, `tag_deleted`, `protected_changed`,
`action_queued`, `action_started`, `action_completed`, `action_failed`.

## Run

```sh
go build -o bin/github-res ./cmd/github-res
./bin/github-res -addr :8091 -nats nats://127.0.0.1:4222 \
  -seed 'easydev-org/easy-agent:main:main,release/*' -poll 2s -run-delay 1500ms
```

Dev backend is an in-memory fake (`resources/github/githubres.Fake`) with a poller
that simulates external pushes/tags/protected-branch changes so events can be exercised
end to end. Admin HTTP: `GET /healthz`, `POST /v1/seed`, `POST /v1/mutate` (dev only).
