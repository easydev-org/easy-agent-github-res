// lgh is the local GitHub-subset CLI for github-proxy. It NEVER talks to
// github.com: every read is served from the proxy's local cache, every write
// is stored locally (and workflows are dispatched through the proxy's outbound
// worker to real GitHub Actions).
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

type config struct {
	Host       string `json:"host"`
	Token      string `json:"token"`
	AdminToken string `json:"admin_token,omitempty"`
}

var cfg config

func cfgPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "lgh", "config.json")
}

func loadConfig() {
	cfg.Host = os.Getenv("LGH_HOST")
	cfg.Token = os.Getenv("LGH_TOKEN")
	cfg.AdminToken = os.Getenv("LGH_ADMIN_TOKEN")
	if b, err := os.ReadFile(cfgPath()); err == nil {
		var c config
		if json.Unmarshal(b, &c) == nil {
			if cfg.Host == "" {
				cfg.Host = c.Host
			}
			if cfg.Token == "" {
				cfg.Token = c.Token
			}
			if cfg.AdminToken == "" {
				cfg.AdminToken = c.AdminToken
			}
		}
	}
	if cfg.Host == "" {
		cfg.Host = "http://127.0.0.1:8095"
	}
	cfg.Host = strings.TrimRight(cfg.Host, "/")
}

func saveConfig() {
	p := cfgPath()
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		fail(err)
	}
	b, _ := json.MarshalIndent(cfg, "", "  ")
	if err := os.WriteFile(p, b, 0600); err != nil {
		fail(err)
	}
}

func fail(err error) {
	if err == nil {
		return
	}
	fmt.Fprintln(os.Stderr, "error:", err)
	os.Exit(1)
}

func usage() {
	fmt.Print(`lgh - local GitHub proxy CLI

Usage: lgh <command> <subcommand> [flags]

Configure:
  auth login --host URL --token TOKEN   save host + subaccount token
  auth status                           show current account and role
  account whoami                        show account/login/role (local)
  account subaccounts [--account NAME]  list subaccounts (needs LGH_ADMIN_TOKEN)
  account whitelist                     show maintainer/developer whitelist (admin)
  account whitelist-add org ORG | repo OWNER/REPO
  account whitelist-remove org ORG | repo OWNER/REPO
  api [-X METHOD] [-f key=value] PATH   call an implemented REST path

Repo:
  repo list [OWNER]
  repo view [OWNER/REPO]
  repo create OWNER/NAME [--description D] [--protected BR,...]
  repo clone [OWNER/REPO] [DIR]
  repo delete OWNER/REPO             (admin token)

Issue:
  issue list|view NUMBER|create --title T [--body B]|comment NUMBER --body B|close NUMBER|reopen NUMBER

PR:
  pr list [--state open|closed|merged|all] | view NUMBER | diff NUMBER | checks NUMBER
  pr create --head BR --base BR --title T [--body B]
  pr comment NUMBER --body B | review NUMBER --approve|--comment B | merge NUMBER [--method merge|squash]
  pr close NUMBER | reopen NUMBER | checkout NUMBER | status

Actions:
  run list | view RUN_ID | watch RUN_ID | cancel RUN_ID | rerun RUN_ID | logs RUN_ID
  workflow list | workflow view FILE | workflow dispatch FILE [--ref BR] [-f k=v]
`)
}

var positionals []string
var flags = map[string]string{}

func parseArgs(args []string) {
	boolFlags := map[string]bool{"approve": true}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if strings.HasPrefix(a, "--") {
			k := strings.TrimPrefix(a, "--")
			if j := strings.Index(k, "="); j >= 0 {
				flags[k[:j]] = k[j+1:]
				continue
			}
			if boolFlags[k] {
				flags[k] = "true"
				continue
			}
			if i+1 < len(args) {
				flags[k] = args[i+1]
				i++
			} else {
				flags[k] = ""
			}
		} else if a == "-X" && i+1 < len(args) {
			flags["X"] = args[i+1]
			i++
		} else if a == "-f" && i+1 < len(args) {
			kv := args[i+1]
			i++
			if j := strings.Index(kv, "="); j > 0 {
				if flags["_f"] == "" {
					flags["_f"] = kv
				} else {
					flags["_f"] += "&" + kv
				}
			}
		} else {
			positionals = append(positionals, a)
		}
	}
}

func apiReq(method, path string, body any, admin bool) ([]byte, int, error) {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	var full string
	if admin {
		full = cfg.Host + path
	} else {
		full = cfg.Host + "/api/v3" + path
	}
	req, err := http.NewRequest(method, full, rd)
	if err != nil {
		return nil, 0, err
	}
	if admin {
		req.Header.Set("X-Admin-Token", cfg.AdminToken)
	} else if cfg.Token != "" {
		req.Header.Set("Authorization", "token "+cfg.Token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		var e struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(b, &e)
		msg := e.Message
		if msg == "" {
			msg = strings.TrimSpace(string(b))
		}
		return b, resp.StatusCode, fmt.Errorf("%s %s: %d %s", method, path, resp.StatusCode, msg)
	}
	return b, resp.StatusCode, nil
}

func mustAPI(method, path string, body any) []byte {
	b, _, err := apiReq(method, path, body, false)
	fail(err)
	return b
}

func decode(b []byte) any {
	var v any
	_ = json.Unmarshal(b, &v)
	return v
}

func printJSON(b []byte) {
	var v any
	if json.Unmarshal(b, &v) != nil {
		fmt.Println(string(b))
		return
	}
	out, _ := json.MarshalIndent(v, "", "  ")
	fmt.Println(string(out))
}

func currentRepo() string {
	if r := flags["repo"]; r != "" {
		return r
	}
	if r := os.Getenv("LGH_REPO"); r != "" {
		return r
	}
	out, err := exec.Command("git", "remote", "get-url", "origin").Output()
	if err != nil {
		return ""
	}
	u := strings.TrimSuffix(strings.TrimSpace(string(out)), ".git")
	if i := strings.Index(u, "://"); i >= 0 {
		u = u[i+3:]
		if j := strings.Index(u, "@"); j >= 0 {
			u = u[j+1:]
		}
		if j := strings.Index(u, "/"); j >= 0 {
			u = u[j+1:]
		}
	} else if i := strings.Index(u, ":"); i >= 0 {
		u = u[i+1:]
	}
	u = strings.TrimPrefix(u, "/")
	parts := strings.Split(u, "/")
	if len(parts) >= 2 {
		return parts[len(parts)-2] + "/" + parts[len(parts)-1]
	}
	return ""
}

func needRepo() (string, string) {
	r := currentRepo()
	p := strings.SplitN(r, "/", 2)
	if len(p) != 2 || p[0] == "" || p[1] == "" {
		fail(fmt.Errorf("cannot determine repository; pass OWNER/REPO or set LGH_REPO"))
	}
	return p[0], p[1]
}

func repoPath(owner, name, rest string) string {
	return "/repos/" + owner + "/" + name + rest
}

func main() {
	loadConfig()
	parseArgs(os.Args[1:])
	if len(positionals) == 0 {
		usage()
		return
	}
	// global flags --host/--token
	if flags["host"] != "" {
		cfg.Host = strings.TrimRight(flags["host"], "/")
	}
	if flags["token"] != "" {
		cfg.Token = flags["token"]
	}
	cmd := positionals[0]
	sub := ""
	if len(positionals) > 1 {
		sub = positionals[1]
	}
	args := positionals[2:]
	switch cmd {
	case "version":
		fmt.Println("lgh 0.0.1 (local github-proxy CLI)")
	case "help", "--help", "-h":
		usage()
	case "auth":
		cmdAuth(sub, args)
	case "account":
		cmdAccount(sub, args)
	case "api":
		cmdAPI(positionals[1:])
	case "repo":
		cmdRepo(sub, args)
	case "issue":
		cmdIssue(sub, args)
	case "pr":
		cmdPR(sub, args)
	case "run":
		cmdRun(sub, args)
	case "workflow":
		cmdWorkflow(sub, args)
	default:
		fail(fmt.Errorf("unknown command %q (try: lgh help)", cmd))
	}
}

func cmdAuth(sub string, args []string) {
	switch sub {
	case "login":
		if flags["host"] != "" {
			cfg.Host = strings.TrimRight(flags["host"], "/")
		}
		if flags["token"] != "" {
			cfg.Token = flags["token"]
		}
		if cfg.AdminToken == "" && flags["admin-token"] != "" {
			cfg.AdminToken = flags["admin-token"]
		}
		if cfg.Token == "" {
			fail(fmt.Errorf("lgh auth login requires --token (a subaccount token created by the proxy admin)"))
		}
		// Verify the token against the proxy and only persist valid subaccount tokens.
		b, code, err := apiReq("GET", "/user", nil, false)
		if err != nil {
			fail(fmt.Errorf("login failed: %w", err))
		}
		_ = code
		u := decode(b).(map[string]any)
		saveConfig()
		fmt.Printf("logged in to %s as subaccount %v (role: %v)\n", cfg.Host, u["login"], u["role"])
	case "token":
		fmt.Println(cfg.Token)
	case "status", "":
		b, _, err := apiReq("GET", "/user", nil, false)
		if err != nil {
			fmt.Println("host:", cfg.Host)
			fmt.Println("authenticated: no")
			fmt.Println("error:", err)
			return
		}
		u := decode(b).(map[string]any)
		fmt.Printf("host: %s\nauthenticated: yes\nlogin: %v\nrole: %v\n", cfg.Host, u["login"], u["role"])
	default:
		fail(fmt.Errorf("unknown auth subcommand %q", sub))
	}
}

func cmdAccount(sub string, args []string) {
	switch sub {
	case "whoami", "":
		printJSON(mustAPI("GET", "/user", nil))
	case "whitelist":
		b, _, err := apiReq("GET", "/admin/whitelist", nil, true)
		fail(err)
		printJSON(b)
	case "whitelist-add":
		kind, val := "org", ""
		if len(args) >= 2 {
			kind, val = args[0], args[1]
		} else if len(args) == 1 {
			val = args[0]
		}
		if flags["org"] != "" {
			kind, val = "org", flags["org"]
		}
		if flags["repo"] != "" {
			kind, val = "repo", flags["repo"]
		}
		b, _, err := apiReq("POST", "/admin/whitelist", map[string]any{"kind": kind, "value": val}, true)
		fail(err)
		printJSON(b)
	case "whitelist-remove":
		kind, val := "org", ""
		if len(args) >= 2 {
			kind, val = args[0], args[1]
		} else if len(args) == 1 {
			val = args[0]
		}
		if flags["org"] != "" {
			kind, val = "org", flags["org"]
		}
		if flags["repo"] != "" {
			kind, val = "repo", flags["repo"]
		}
		b, _, err := apiReq("DELETE", "/admin/whitelist?kind="+kind+"&value="+val, nil, true)
		fail(err)
		printJSON(b)
	case "subaccounts":
		q := ""
		if a := flags["account"]; a != "" {
			q = "?account=" + a
		}
		b, _, err := apiReq("GET", "/admin/subaccounts"+q, nil, true)
		fail(err)
		printJSON(b)
	case "create": // convenience: account create --account A --login L --role R
		b, _, err := apiReq("POST", "/admin/subaccounts", map[string]any{
			"account": flags["account"], "login": flags["login"], "role": flags["role"], "token": flags["sub-token"],
		}, true)
		fail(err)
		printJSON(b)
	default:
		fail(fmt.Errorf("unknown account subcommand %q", sub))
	}
}

func cmdAPI(args []string) {
	if len(args) == 0 {
		fail(fmt.Errorf("usage: lgh api [-X METHOD] [-f k=v] PATH"))
	}
	p := args[0]
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	// restricted: only implemented prefixes
	allowed := []string{"/user", "/rate_limit", "/orgs/", "/users/", "/repos/", "/search/"}
	ok := false
	for _, a := range allowed {
		if strings.HasPrefix(p, a) {
			ok = true
		}
	}
	if !ok {
		fail(fmt.Errorf("lgh api: path %q is not part of the implemented REST subset", p))
	}
	method := flags["X"]
	if method == "" {
		method = "GET"
	}
	var body any
	if f := flags["_f"]; f != "" {
		m := map[string]any{}
		for _, kv := range strings.Split(f, "&") {
			x := strings.SplitN(kv, "=", 2)
			if len(x) == 2 {
				m[x[0]] = x[1]
			}
		}
		body = m
	}
	b, _, err := apiReq(method, p, body, false)
	fail(err)
	printJSON(b)
}

func cmdRepo(sub string, args []string) {
	switch sub {
	case "list":
		org := flags["org"]
		if len(args) > 0 {
			org = args[0]
		}
		if org == "" {
			u := decode(mustAPI("GET", "/user", nil)).(map[string]any)
			org = fmt.Sprint(u["account"])
		}
		b := mustAPI("GET", "/orgs/"+org+"/repos", nil)
		var list []map[string]any
		_ = json.Unmarshal(b, &list)
		for _, r := range list {
			fmt.Printf("%-30s %s\n", r["full_name"], r["description"])
		}
	case "view":
		o, n := needRepo()
		if len(args) > 0 {
			p := strings.SplitN(args[0], "/", 2)
			if len(p) == 2 {
				o, n = p[0], p[1]
			}
		}
		b := mustAPI("GET", repoPath(o, n, ""), nil)
		r := decode(b).(map[string]any)
		fmt.Printf("name: %v\nowner: %v\ndefault_branch: %v\ndescription: %v\nclone_url: %v\n", r["name"], o, r["default_branch"], r["description"], r["clone_url"])
	case "create":
		if len(args) == 0 {
			fail(fmt.Errorf("usage: lgh repo create OWNER/NAME [--description D] [--protected BR,...]"))
		}
		p := strings.SplitN(args[0], "/", 2)
		if len(p) != 2 {
			fail(fmt.Errorf("repo must be OWNER/NAME"))
		}
		body := map[string]any{"name": p[1], "description": flags["description"], "default_branch": flags["default-branch"]}
		if pr := flags["protected"]; pr != "" {
			body["protected"] = strings.Split(pr, ",")
		}
		b := mustAPI("POST", "/orgs/"+p[0]+"/repos", body)
		printJSON(b)
	case "clone":
		var o, n, dir string
		if len(args) > 0 {
			p := strings.SplitN(args[0], "/", 2)
			if len(p) == 2 {
				o, n = p[0], p[1]
			}
		} else {
			o, n = needRepo()
		}
		if len(args) > 1 {
			dir = args[1]
		} else {
			dir = n
		}
		u := fmt.Sprintf("%s/%s/%s.git", cfg.Host, o, n)
		// pass token via credential helper env instead of URL so it is not persisted in remote URL
		cmd := exec.Command("git", "clone", u, dir)
		cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0",
			"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=credential.helper",
			"GIT_CONFIG_VALUE_0=!f() { echo username=x-access-token; echo password=$LGH_TOKEN; }; f")
		cmd.Env = append(cmd.Env, "LGH_TOKEN="+cfg.Token)
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		fail(cmd.Run())
		// configure repo-local credential helper for future push/pull
		c2 := exec.Command("git", "-C", dir, "config", "credential.helper",
			`!f() { echo username=x-access-token; echo password=${LGH_TOKEN:-$(lgh auth token 2>/dev/null)}; }; f`)
		_ = c2.Run()
	case "delete":
		if len(args) == 0 {
			fail(fmt.Errorf("usage: lgh repo delete OWNER/REPO (admin)"))
		}
		p := strings.SplitN(args[0], "/", 2)
		b, _, err := apiReq("DELETE", "/admin/repos?owner="+p[0]+"&name="+p[1], nil, true)
		fail(err)
		printJSON(b)
	default:
		fail(fmt.Errorf("unknown repo subcommand %q", sub))
	}
}

func cmdIssue(sub string, args []string) {
	o, n := needRepo()
	switch sub {
	case "list":
		b := mustAPI("GET", repoPath(o, n, "/issues"), nil)
		var list []map[string]any
		_ = json.Unmarshal(b, &list)
		for _, it := range list {
			fmt.Printf("#%v %-8v %s\n", it["number"], it["state"], it["title"])
		}
	case "view":
		if len(args) == 0 {
			fail(fmt.Errorf("usage: lgh issue view NUMBER"))
		}
		b := mustAPI("GET", repoPath(o, n, "/issues/"+args[0]), nil)
		it := decode(b).(map[string]any)
		fmt.Printf("#%v %s (%v)\n%v\n", it["number"], it["title"], it["state"], it["body"])
		cb := mustAPI("GET", repoPath(o, n, "/issues/"+args[0]+"/comments"), nil)
		var cs []map[string]any
		_ = json.Unmarshal(cb, &cs)
		for _, c := range cs {
			u, _ := c["user"].(map[string]any)
			fmt.Printf("\n--- %v ---\n%v\n", u["login"], c["body"])
		}
	case "create":
		title, body := flags["title"], flags["body"]
		if len(args) > 0 && title == "" {
			title = args[0]
		}
		b := mustAPI("POST", repoPath(o, n, "/issues"), map[string]any{"title": title, "body": body})
		it := decode(b).(map[string]any)
		fmt.Printf("created issue #%v\n", it["number"])
	case "comment":
		if len(args) == 0 {
			fail(fmt.Errorf("usage: lgh issue comment NUMBER --body B"))
		}
		mustAPI("POST", repoPath(o, n, "/issues/"+args[0]+"/comments"), map[string]any{"body": flags["body"]})
		fmt.Println("commented on issue #" + args[0])
	case "close", "reopen":
		if len(args) == 0 {
			fail(fmt.Errorf("usage: lgh issue %s NUMBER", sub))
		}
		state := "closed"
		if sub == "reopen" {
			state = "open"
		}
		mustAPI("PATCH", repoPath(o, n, "/issues/"+args[0]), map[string]any{"state": state})
		fmt.Printf("issue #%s %s\n", args[0], state)
	default:
		fail(fmt.Errorf("unknown issue subcommand %q", sub))
	}
}

func cmdPR(sub string, args []string) {
	o, n := needRepo()
	switch sub {
	case "list":
		q := ""
		if s := flags["state"]; s != "" {
			q = "?state=" + s
		}
		b := mustAPI("GET", repoPath(o, n, "/pulls"+q), nil)
		var list []map[string]any
		_ = json.Unmarshal(b, &list)
		for _, p := range list {
			fmt.Printf("#%v %-6v %s (%v <- %v)\n", p["number"], p["state"], p["title"], headRef(p), baseRef(p))
		}
	case "view":
		if len(args) == 0 {
			fail(fmt.Errorf("usage: lgh pr view NUMBER"))
		}
		b := mustAPI("GET", repoPath(o, n, "/pulls/"+args[0]), nil)
		p := decode(b).(map[string]any)
		fmt.Printf("#%v %s\nstate: %v  draft: %v\n%v <- %v\n\n%v\n", p["number"], p["title"], p["state"], p["draft"], headRef(p), baseRef(p), p["body"])
		if cs, ok := p["comments"].([]any); ok {
			for _, c := range cs {
				m := c.(map[string]any)
				fmt.Printf("\n--- comment %v ---\n%v\n", m["id"], m["body"])
			}
		}
		if rv, ok := p["reviews"].([]any); ok {
			for _, r := range rv {
				m := r.(map[string]any)
				fmt.Printf("\n--- review %v ---\n%v\n", m["state"], m["body"])
			}
		}
	case "diff":
		if len(args) == 0 {
			fail(fmt.Errorf("usage: lgh pr diff NUMBER"))
		}
		b := mustAPI("GET", repoPath(o, n, "/pulls/"+args[0]+"/diff"), nil)
		fmt.Print(string(b))
	case "checks":
		if len(args) == 0 {
			fail(fmt.Errorf("usage: lgh pr checks NUMBER"))
		}
		b := mustAPI("GET", repoPath(o, n, "/pulls/"+args[0]+"/checks"), nil)
		var list []map[string]any
		_ = json.Unmarshal(b, &list)
		if len(list) == 0 {
			fmt.Println("no checks")
		}
		for _, c := range list {
			fmt.Printf("%-20v %-12v %v\n", c["name"], c["status"], c["conclusion"])
		}
	case "create":
		head, base, title := flags["head"], flags["base"], flags["title"]
		if len(args) > 0 && title == "" {
			title = args[0]
		}
		b := mustAPI("POST", repoPath(o, n, "/pulls"), map[string]any{"head": head, "base": base, "title": title, "body": flags["body"], "draft": flags["draft"] == "true"})
		p := decode(b).(map[string]any)
		fmt.Printf("created pull request #%v\n", p["number"])
	case "comment":
		if len(args) == 0 {
			fail(fmt.Errorf("usage: lgh pr comment NUMBER --body B"))
		}
		mustAPI("POST", repoPath(o, n, "/pulls/"+args[0]+"/comments"), map[string]any{"body": flags["body"]})
		fmt.Println("commented on PR #" + args[0])
	case "review":
		if len(args) == 0 {
			fail(fmt.Errorf("usage: lgh pr review NUMBER --approve | --comment B"))
		}
		ev, body := "COMMENT", flags["body"]
		if flags["approve"] == "true" {
			ev = "APPROVE"
		} else if flags["request-changes"] == "true" {
			ev = "REQUEST_CHANGES"
		}
		if flags["comment"] != "" && body == "" {
			body = flags["comment"]
		}
		mustAPI("POST", repoPath(o, n, "/pulls/"+args[0]+"/reviews"), map[string]any{"event": ev, "body": body})
		fmt.Println("reviewed PR #" + args[0])
	case "merge":
		if len(args) == 0 {
			fail(fmt.Errorf("usage: lgh pr merge NUMBER [--method merge|squash|rebase]"))
		}
		m := flags["method"]
		if m == "" {
			m = "merge"
		}
		b := mustAPI("PUT", repoPath(o, n, "/pulls/"+args[0]+"/merge"), map[string]any{"merge_method": m})
		printJSON(b)
	case "close", "reopen":
		if len(args) == 0 {
			fail(fmt.Errorf("usage: lgh pr %s NUMBER", sub))
		}
		b := mustAPI("POST", repoPath(o, n, "/pulls/"+args[0]+"/"+sub), nil)
		p := decode(b).(map[string]any)
		fmt.Printf("PR #%s is now %v\n", args[0], p["state"])
	case "checkout":
		if len(args) == 0 {
			fail(fmt.Errorf("usage: lgh pr checkout NUMBER"))
		}
		b := mustAPI("GET", repoPath(o, n, "/pulls/"+args[0]), nil)
		p := decode(b).(map[string]any)
		head := headRef(p)
		run := func(args ...string) {
			c := exec.Command("git", args...)
			c.Stdout, c.Stderr = os.Stdout, os.Stderr
			fail(c.Run())
		}
		run("fetch", "origin", head)
		run("checkout", "-B", head, "FETCH_HEAD")
		fmt.Printf("switched to branch %q (PR #%s)\n", head, args[0])
	case "status":
		// PRs opened from current branch
		out, _ := exec.Command("git", "rev-parse", "--abbrev-ref", "HEAD").Output()
		branch := strings.TrimSpace(string(out))
		b := mustAPI("GET", repoPath(o, n, "/pulls?state=open"), nil)
		var list []map[string]any
		_ = json.Unmarshal(b, &list)
		found := false
		for _, p := range list {
			if headRef(p) == branch {
				fmt.Printf("PR #%v for branch %s: %v (%v)\n", p["number"], branch, p["title"], p["state"])
				found = true
			}
		}
		if !found {
			fmt.Printf("no open pull request for branch %s\n", branch)
		}
	default:
		fail(fmt.Errorf("unknown pr subcommand %q", sub))
	}
}

func headRef(p map[string]any) string {
	if h, ok := p["head"].(map[string]any); ok {
		return fmt.Sprint(h["ref"])
	}
	return ""
}
func baseRef(p map[string]any) string {
	if h, ok := p["base"].(map[string]any); ok {
		return fmt.Sprint(h["ref"])
	}
	return ""
}

func cmdRun(sub string, args []string) {
	o, n := needRepo()
	switch sub {
	case "list":
		b := mustAPI("GET", repoPath(o, n, "/actions/runs"), nil)
		var out struct {
			Runs []map[string]any `json:"workflow_runs"`
		}
		_ = json.Unmarshal(b, &out)
		for _, r := range out.Runs {
			fmt.Printf("%v %-12v %-10v %v (%v)\n", r["id"], r["status"], r["conclusion"], r["workflow"], r["head_branch"])
		}
	case "view":
		if len(args) == 0 {
			fail(fmt.Errorf("usage: lgh run view RUN_ID"))
		}
		b := mustAPI("GET", repoPath(o, n, "/actions/runs/"+args[0]), nil)
		printJSON(b)
	case "watch":
		if len(args) == 0 {
			fail(fmt.Errorf("usage: lgh run watch RUN_ID"))
		}
		for {
			b := mustAPI("GET", repoPath(o, n, "/actions/runs/"+args[0]), nil)
			r := decode(b).(map[string]any)
			fmt.Printf("%v %v\n", r["status"], r["conclusion"])
			if r["status"] == "completed" {
				return
			}
			time.Sleep(2 * time.Second)
		}
	case "cancel", "rerun":
		if len(args) == 0 {
			fail(fmt.Errorf("usage: lgh run %s RUN_ID", sub))
		}
		mustAPI("POST", repoPath(o, n, "/actions/runs/"+args[0]+"/"+sub), nil)
		fmt.Printf("run #%s %s requested\n", args[0], sub)
	case "logs":
		if len(args) == 0 {
			fail(fmt.Errorf("usage: lgh run logs RUN_ID"))
		}
		req, _ := http.NewRequest("GET", cfg.Host+"/api/v3"+repoPath(o, n, "/actions/runs/"+args[0]+"/logs"), nil)
		req.Header.Set("Authorization", "token "+cfg.Token)
		resp, err := http.DefaultClient.Do(req)
		fail(err)
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		if resp.StatusCode >= 400 {
			fail(fmt.Errorf("%d %s", resp.StatusCode, strings.TrimSpace(string(b))))
		}
		fmt.Printf("source: %s\n", resp.Header.Get("X-Log-Source"))
		fmt.Print(string(b))
	default:
		fail(fmt.Errorf("unknown run subcommand %q", sub))
	}
}

func cmdWorkflow(sub string, args []string) {
	o, n := needRepo()
	switch sub {
	case "list":
		b := mustAPI("GET", repoPath(o, n, "/actions/workflows"), nil)
		var out struct {
			Workflows []map[string]any `json:"workflows"`
		}
		_ = json.Unmarshal(b, &out)
		for _, w := range out.Workflows {
			fmt.Printf("%v\t%v\n", w["id"], w["path"])
		}
	case "view":
		if len(args) == 0 {
			fail(fmt.Errorf("usage: lgh workflow view FILE"))
		}
		ref := flags["ref"]
		q := ""
		if ref != "" {
			q = "?ref=" + ref
		}
		b := mustAPI("GET", repoPath(o, n, "/contents/.github/workflows/"+args[0]+q), nil)
		m := decode(b).(map[string]any)
		if enc, _ := m["encoding"].(string); enc == "base64" {
			fmt.Println("(base64 content)")
		}
		printJSON(b)
	case "dispatch":
		if len(args) == 0 {
			fail(fmt.Errorf("usage: lgh workflow dispatch FILE [--ref BR] [-f k=v]"))
		}
		body := map[string]any{"ref": flags["ref"]}
		if f := flags["_f"]; f != "" {
			in := map[string]string{}
			for _, kv := range strings.Split(f, "&") {
				x := strings.SplitN(kv, "=", 2)
				if len(x) == 2 {
					in[x[0]] = x[1]
				}
			}
			body["inputs"] = in
		}
		b := mustAPI("POST", repoPath(o, n, "/actions/workflows/"+args[0]+"/dispatches"), body)
		r := decode(b).(map[string]any)
		fmt.Printf("dispatched run %v (status %v)\n", r["run_id"], r["status"])
	default:
		fail(fmt.Errorf("unknown workflow subcommand %q", sub))
	}
}

var _ = strconv.Itoa
