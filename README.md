# easy-agent-github-res

Local-only **github-proxy** + ARP GitHub resource service for easy-agent.

- **No dependency on github.com for clients**: `lgh` (included CLI) and agents talk only
  to the proxy. No webhooks. Any-location deployable (single directory, PVC-friendly).
- **Storage**: one bare git repository per project under `<dir>/repos/<owner>/<repo>.git`
  (branches/tags are normal git refs — same model as GitLab/Forgejo: many branches per
  bare repo, never one repo per branch) + SQLite metadata `<dir>/proxy.db` (WAL) +
  cached logs under `<dir>/logs/`.
- **Accounts**: local accounts with **subaccounts** mapped to roles
  `maintainer` (30) / `developer` (20) / `watcher` (10) / `tourist` (5, anonymous or any
  token on a non-whitelisted repo). Subaccount tokens authenticate REST (`Authorization:
  token <t>` or `Bearer`) and Git Smart HTTP (Basic: any username, password = token).
- **Whitelist policy**: `maintainer`/`developer` privileges are only granted on repos
  created through the proxy (`source=local`) or on repos/orgs explicitly added to the
  admin whitelist. Every other repo (e.g. mirrored upstream repos) is limited to
  `watcher`/`tourist` (read-only) for everyone, regardless of the subaccount role.
- **Real `gh` CLI compatible**: HTTPS (`-tls-cert`/`-tls-key`), GraphQL shim for the
  gh 2.46 queries (auth status, repo create/list/view/delete, issue/pr/run/workflow
  views & mutations), plus REST endpoints gh uses. Responses are pruned to the
  requested GraphQL fields so gh's strict decoder accepts them. (gh requires HTTPS
  for enterprise hosts; `gh pr checkout` with a non-default port is a known gh
  limitation.)
- **REST subset** under `/api/v3` for `lgh`: user, org/user repos, repo, branches, tags,
  contents, git refs, pulls (incl. comments/reviews/merge/close/reopen/checks/diff),
  issues, actions (runs/jobs/cancel/rerun/logs/workflows/dispatch), local-only search,
  events. GraphQL is not needed.
- **Git Smart HTTP** at `http://<host>/<owner>/<repo>.git` (backed by `git-http-backend`).
- **Actions pass through to real GitHub** (no local runner): a workflow dispatch is
  recorded locally as `queued` + an outbox `dispatch` row. The outbound worker — the
  only component that ever contacts GitHub — dispatches via the GitHub REST API, polls
  run/job state, and caches logs locally. `lgh run list/view/watch/logs` read only the
  local cache (`X-Log-Source: local-cache`). Without a GitHub token, runs stay
  `awaiting_github_token` and nothing touches the network.
- **Outbound proxy**: `-github-proxy http://mihomo.infra.svc:7890` configures the HTTP(S)
  proxy used for all GitHub API calls (falls back to `HTTPS_PROXY`/`HTTP_PROXY`).
- **ARP service** over NATS keeps the original resource types (`github.repo`,
  `github.branch`, `github.pr`), roles, methods and event poller, now backed by the real
  on-disk store.

## Run

```sh
go build -o bin/github-res ./cmd/github-res
go build -o bin/lgh ./cmd/lgh

./bin/github-res \
  -dir /data/github-proxy \
  -addr 127.0.0.1:8095 -host http://127.0.0.1:8095 \
  -admin-token "$ADMIN_TOKEN" \
  -nats nats://127.0.0.1:4222 \
  -github-token "$GH_TOKEN" \
  -github-proxy http://mihomo.infra.svc:7890 \
  -sync-poll 5s
```

Flags: `-dir`, `-addr`, `-host`, `-admin-token`, `-github-token` (fallback token; per
account tokens can be stored via admin API), `-github-api`, `-github-proxy`, `-nats`
(empty disables ARP), `-poll`, `-run-poll`, `-sync-poll`, `-worker`, `-seed`,
`-tls-cert`, `-tls-key` (HTTPS, required by real gh CLI).

### Admin API (`X-Admin-Token`)

- `POST /admin/accounts` `{name, github_token}`
- `GET|POST /admin/subaccounts` `{account, login, role, scope?, token?}` -> returns token
- `POST /admin/repos` `{owner, name, default_branch?, description?, source?, protected?}`
- `DELETE /admin/repos?owner=&name=`
- `GET|POST|DELETE /admin/whitelist` (`{kind:"org"|"repo", value}` / `?kind=&value=`)
- `GET /admin/events?since=&resource_id=`
- `POST /admin/hook/pre-receive` (internal Git hook callback enforcing whitelist + protection)

## lgh CLI

```sh
lgh auth login --host http://127.0.0.1:8095 --token <subaccount-token>
lgh auth status
lgh repo list | view | create OWNER/NAME | clone | delete
lgh pr list | view | diff | checks | create | comment | review | merge | close | reopen | checkout | status
lgh issue list | view | create | comment | close | reopen
lgh run list | view | watch | cancel | rerun | logs
lgh workflow list | view | dispatch
lgh account whoami | subaccounts | whitelist | whitelist-add | whitelist-remove
lgh api [-X METHOD] [-f k=v] PATH    # restricted to implemented REST paths
```

`lgh` never contacts GitHub. `repo clone` uses a credential helper driven by
`LGH_TOKEN`/`lgh auth token`, so tokens are not written into remote URLs.

## Tests

```sh
go test ./...
```

Real gh CLI 2.46 smoke (HTTPS):
```sh
gh auth status
gh repo create easydev-org-test/demo-gh --public
gh repo list easydev-org-test
gh repo clone easydev-org-test/demo-gh
gh issue create/list/view/comment/close/reopen
gh pr create/list/view/checks/comment/review/diff/merge/close/reopen
gh workflow list/view [--yaml]/run; gh run list/view/cancel/rerun
gh repo delete easydev-org-test/demo-gh --yes
```

Covers: SQLite store + bare git ops, REST PR/issue/action flow, role/whitelist
enforcement (REST and Git push), Git Smart HTTP clone/push, and the outbound worker
against a fake GitHub API including dispatch, status polling, job/log caching, cancel,
and a forwarding proxy verifying `-github-proxy`.
