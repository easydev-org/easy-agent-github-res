package proxy

import (
	"os"
	"path/filepath"
	"strings"
)

// hookTemplate is installed as <bare>/hooks/<name>. Git runs hooks inside the
// git-http-backend process; per-request identity is passed via CGI env vars
// (GH_PROXY_OWNER/NAME/USER/ROLE), so concurrent pushes cannot mix.
// Both hooks call the proxy's /admin/hook/<name> endpoint and never share
// process-global state.
const hookTemplate = `#!/bin/sh
# installed by github-proxy (__NAME__)
while read old new ref; do
  [ -z "$ref" ] && continue
  resp=$(curl -sk -m 10 -X POST \
    -H "Content-Type: application/json" \
    -H "X-Admin-Token: __TOKEN__" \
    -d "{\"owner\":\"$GH_PROXY_OWNER\",\"name\":\"$GH_PROXY_NAME\",\"ref\":\"$ref\",\"old\":\"$old\",\"new\":\"$new\",\"login\":\"$GH_PROXY_USER\",\"role\":\"$GH_PROXY_ROLE\"}" \
    "__URL__" 2>/dev/null)
  case "$resp" in
    *'"ok":true'*) ;;
    *)
      msg=$(printf '%s' "$resp" | sed -n 's/.*"reason":"\([^"]*\)".*/\1/p')
      [ -z "$msg" ] && msg="push rejected by github-proxy"
      echo "remote: $msg" >&2
      exit 1
      ;;
  esac
__EXTRA__
done
exit 0
`

// identityCheck is appended to the pre-receive hook only (post-receive cannot
// reject a push). New commits must carry the pushing subaccount's identity.
const identityCheck = `  case "$ref" in
    refs/heads/*)
      if [ -n "$(printf '%s' "$new" | tr -d '0')" ]; then
        if [ -n "$(printf '%s' "$old" | tr -d '0')" ]; then
          rng="$old..$new"
        else
          rng="$new --not --all"
        fi
        want_name="$GH_PROXY_USER"
        want_email="$GH_PROXY_USER@github-proxy.local"
        bad=$(git log --format='%an %ae|%cn %ce' $rng 2>/dev/null | while IFS='|' read a c; do
          if [ "$a" != "$want_name $want_email" ] || [ "$c" != "$want_name $want_email" ]; then
            echo "$a / $c"; break
          fi
        done)
        if [ -n "$bad" ]; then
          echo "commit identity must be '$want_name <$want_email>' (got: $bad); run: git config user.name '$want_name' && git config user.email '$want_email'" >&2
          exit 1
        fi
      fi
      ;;
  esac
`

// InstallHook writes/updates the pre-receive (and post-receive) hooks of the
// bare repo. hookBase is the proxy's /admin/hook URL prefix.
func InstallHook(dir, hookBase, adminToken string) error {
	hooksDir := filepath.Join(dir, "hooks")
	if err := os.MkdirAll(hooksDir, 0700); err != nil {
		return err
	}
	for _, name := range []string{"pre-receive", "post-receive"} {
		extra := ""
		if name == "pre-receive" {
			extra = identityCheck
		}
		script := strings.NewReplacer(
			"__NAME__", name,
			"__TOKEN__", shellQuote(adminToken),
			"__URL__", hookBase+"/"+name,
			"__EXTRA__", extra,
		).Replace(hookTemplate)
		p := filepath.Join(hooksDir, name)
		if cur, err := os.ReadFile(p); err == nil && string(cur) == script {
			continue
		}
		tmp := p + ".tmp"
		// The script embeds the admin token: keep it owner-only (git executes
		// hooks via the repository owner's process).
		if err := os.WriteFile(tmp, []byte(script), 0700); err != nil {
			return err
		}
		if err := os.Rename(tmp, p); err != nil {
			return err
		}
	}
	_, err := git(dir, "maintainer", "config", "core.hooksPath", hooksDir)
	return err
}

// shellQuote makes s safe inside a double-quoted shell string.
func shellQuote(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	s = strings.ReplaceAll(s, `$`, `\$`)
	s = strings.ReplaceAll(s, "`", "\\`")
	return s
}

var _ = strings.TrimSpace
