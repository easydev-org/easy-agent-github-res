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
- **Real `gh` CLI compatible**: HTTPS (`-tls-cert`/`-tls-key`), **real GraphQL**
  execution via `graphql-go` against the **full GitHub public GraphQL schema**
  (`internal/proxy/gqlschema/schema.graphql`, 76k lines; regenerated from
  docs.github.com). Standard parsing/validation/introspection/variables/aliases/
  fragments are handled by the engine; resolvers and mutations are wired to the
  local Store. Unknown fields/arguments fail GraphQL validation with standard
  errors; unsupported mutations return errors. (gh requires HTTPS for enterprise
  hosts; `gh pr checkout` with a non-default port is a known gh limitation.)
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
- **ARP service** over NATS exposes the resource types (`github.repo`,
  `github.branch`, `github.pr`, `github.issue`), roles (maintainer/developer/watcher),
  methods and the event poller, backed by the real on-disk store.
- **Account permission model**: core binds each `(agent, github-res)` to exactly one
  account id and injects it into every invoke; the ARP service's `AccountStore`
  (`proxy.NewARPAccountStore(st)`, persisted in the proxy SQLite DB as
  `arp_accounts`/`arp_account_resources` — separate from the `gh`-CLI `accounts`/
  `subaccounts` tables) holds each account's resource list with roles, and the SDK
  resolves `ctx.Role` from it. The provider never sees agent ids. Branch/PR/run
  ownership is tracked per account id, so two accounts sharing the same repo (or the
  same branch/PR resource) never leak or modify each other's objects. Events are routed
  by account: repo-level events go to the repo resource with a role filter
  (the event's fixed role set: watcher = `tag_created`; developer = `tag_created` +
  PR/issue interaction events; maintainer = inbound `pr_opened`/`issue_opened`/
  `issue_updated`), object events (branch/PR/issue) go to the object resource; the
  dispatcher publishes only to accounts holding the target with a matching role and
  core maps `account_id → agent_id`. There is no `watch_add`/`watch_remove`
  subscription API; `notify_events` lists the fixed set for the caller's role.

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

## Client: real `gh` CLI only

`lgh` has been removed. Use the upstream GitHub CLI (`gh`) against the proxy;
everything below works with `gh` 2.46 (HTTPS required for enterprise hosts):

```sh
export GH_HOST=localhost:18443
printf '%s' "$SUBACCOUNT_TOKEN" | gh auth login --hostname "$GH_HOST" --with-token
gh auth status                                  # shows only the local subaccount
gh repo create ACCOUNT/REPO --public
gh repo list ACCOUNT | view | clone | delete
gh issue create|list|view|comment|close|reopen
gh pr create|list|view|checks|comment|review|diff|merge|close|reopen
gh workflow list|view [--yaml]|run
gh run list|view|cancel|rerun
gh api /repos/OWNER/REPO ...
```

Additional supported commands:
- `gh release list|view|create|edit|delete|upload|download` (assets stored under `<dir>/assets/`; tags auto-created on release create)
- `gh label list|create|edit|delete|clone` (GitHub default labels seeded for new repos; issue labels usable via `gh issue create/edit --label`)
- `gh repo edit` (allowlisted fields ONLY: `name` (rename), `description`, `default_branch`; any other field such as `homepage`, `has_issues`, `has_wiki`, `has_projects`, `visibility`, `topics`, merge settings is rejected with HTTP 422 `unsupported by github-proxy: repository field ...`)
- `gh repo rename` (same allowlist; moves the bare repo and cascades metadata)

Git push/pull uses the subaccount token (any username, password = token). New
commits **must** be authored and committed as the pushing subaccount
(`git config user.name "$LOGIN"` and `git config user.email "$LOGIN@github-proxy.local"`),
otherwise the pre-receive hook rejects the push. Merge commits created by the
proxy are authored by the merging subaccount.

Unsupported REST paths / GraphQL queries return an explicit `unsupported by
github-proxy` / `UNSUPPORTED` error; there is no fallback to real GitHub.

## Push → real GitHub and Actions

- Actions are still never executed locally. `workflow_dispatch` is queued and
  dispatched to GitHub by the outbound worker (via `-github-proxy` if set);
  status/jobs/logs are cached locally and served to `gh run ...`. Runs queued
  before a GitHub token existed are re-queued automatically once one is set.
- **Run id mapping**: `run_id_map` records (local run id, upstream GitHub run id,
  url, attempt, matched_by). Dispatch matching uses the dispatch time window plus
  head SHA and never reuses an upstream run already mapped to another local run
  (so concurrent dispatches don't collide); reruns keep history per attempt.
  `gh run view/list` return both `id` (local) and `upstream_run_id`. **Run API
  endpoints accept local proxy run ids only** (a GitHub run id is 404). The
  upstream id is exposed for reference/UI links only.
- **Upstream run discovery**: the worker polls `GET /repos/{o}/{r}/actions/runs`
  for repos that have an `upstream_url` (push/PR/schedule/workflow_dispatch
  done directly on GitHub), ingests unseen runs as local runs (`actor=github:<event>`,
  `sync_state=synced`, mapped via `run_id_map` with `matched_by=discovery`) and
  caches their jobs/logs. Incremental via `sync_cursors` key `runs:<owner>/<name>`.
  Pending locally-dispatched runs are also claimed by the same pass.
- If a repo has an `upstream_url` (admin: `POST /admin/upstream
  {owner,name,url}` or created with `source`), pushes are also mirrored to the
  upstream GitHub repo by the worker (`git push` with the account's GitHub
  token), so `push`-triggered GitHub Actions run there.

## External GitHub repositories (read-only, no forks)

- `gh search repos ...` hits `GET /api/v3/search/repositories`, which returns
  local repos plus public upstream results fetched by the outbound worker
  through `-github-proxy` and cached in SQLite (10 min TTL). Private upstream
  results are always filtered out.
- `gh repo view/clone OWNER/REPO` and `git clone` on an unknown repository
  mirror it on demand from GitHub (bare, branches+tags only) and refresh it on
  read (check-on-read: `git fetch --prune` before serving refs) so clones always
  get the latest upstream state. Mirrored repos are stored with
  `source=mirror` and `upstream_url`, and have **no fork relationship**.
- External repos are **strictly read-only** for every role, whitelist entry,
  subaccount and tourist: pushes (pre-receive + receive-pack + Store guards),
  branches, tags, PRs, issues, comments, reviews, workflow dispatch/cancel/rerun,
  repo delete, watch subscriptions and repo settings are all rejected with
  `external repository is read-only`. To change an external repo, create a new
  local repo via the proxy (`gh repo create`) and push your changes there.
- Only public upstream repos are mirrored (done by the worker; never a
  subaccount's token), so a server GitHub token cannot leak private repos.
- Local repos keep an optional `upstream_url` (`POST /admin/upstream`) which
  mirrors *pushes* to the matching GitHub repo so push-triggered GitHub Actions
  run there; this does not make them external/read-only.

## Subaccount scope & lifecycle

- `scope`: `*` (default) or comma-separated `owner/name`, `owner/*`,
  `repo:owner/name`; out-of-scope repos return 404.
- `PATCH /admin/subaccounts/<login>` `{disabled, role, scope}` (disable is
  immediate), `DELETE /admin/subaccounts/<login>`, `POST /admin/rotate-token
  {login}`. Invalid/disabled/rotated tokens are rejected with 401 even on
  read paths (anonymous read-only `tourist` only when no credentials are sent).
- Anonymous (no token) access is read-only `tourist`, and only sees repos
  allowed by the whitelist policy like any other caller.

## Deploy (container / Kubernetes)

```sh
docker build -t ghcr.io/easydev-org/easy-agent-github-res:latest .
# deploy/ has PVC, Deployment (1 replica, Recreate), Service, example Secret + Ingress
kubectl apply -f deploy/k8s/namespace.yaml
kubectl -n develop create secret generic github-proxy-secrets \
  --from-literal=admin-token="$(openssl rand -hex 24)" --from-literal=github-token=""
kubectl apply -f deploy/k8s/pvc.yaml -f deploy/k8s/deployment.yaml -f deploy/k8s/service.yaml
```

- Tokens can be given as files (`-admin-token-file`, `-github-token-file`) or env
  (`GITHUB_PROXY_ADMIN_TOKEN`) instead of command-line flags.
- SIGTERM/SIGINT triggers graceful HTTP shutdown.
- The image contains `git`, `git-http-backend`, `curl` (hook callbacks) and CA certs.
- Single replica only: SQLite + bare repos are single-writer on one RWO PVC.
- Set `-host` to the URL clients use (ingress host or `https://...`), and `-github-proxy`
  when the pod needs an outbound HTTP proxy to reach GitHub.

## Operations hardening

- `/readyz` (DB ping), `/metrics` (Prometheus text: requests/errors/repos/runs/outbox/accounts).
- Structured access logs on stderr (method, path, status, bytes, ms, request_id, remote IP; no
  bodies or credentials); `X-Request-Id` is echoed/generated per request.
- Admin token is compared in constant time; hook scripts and the SQLite file are owner-only
  (0700/0600). Admin token can come from `-admin-token-file` or `GITHUB_PROXY_ADMIN_TOKEN`.
- Graceful shutdown on SIGTERM/SIGINT.
- Single replica by design (SQLite single-writer); no private-repository support (all repos are
  public/readable per role+scope+whitelist policy).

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
