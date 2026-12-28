package proxy

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// hookTemplate is installed as <bare>/hooks/pre-receive. Git runs it inside
// the git-http-backend process; per-request identity is passed via CGI env
// vars (GH_PROXY_OWNER/NAME/USER/ROLE), so concurrent pushes cannot mix.
// It calls the proxy's /admin/hook/pre-receive endpoint, which enforces
// whitelist, protected branches, branch ownership and tag permissions.
const hookTemplate = `#!/bin/sh
# installed by github-proxy
while read old new ref; do
  [ -z "$ref" ] && continue
  resp=$(curl -sk -m 10 -X POST \
    -H "Content-Type: application/json" \
    -H "X-Admin-Token: %s" \
    -d "{\"owner\":\"$GH_PROXY_OWNER\",\"name\":\"$GH_PROXY_NAME\",\"ref\":\"$ref\",\"old\":\"$old\",\"new\":\"$new\",\"login\":\"$GH_PROXY_USER\",\"role\":\"$GH_PROXY_ROLE\"}" \
    "%s" 2>/dev/null)
  case "$resp" in
    *'"ok":true'*) ;;
    *)
      msg=$(printf '%%s' "$resp" | sed -n 's/.*"reason":"\([^"]*\)".*/\1/p')
      [ -z "$msg" ] && msg="push rejected by github-proxy"
      echo "remote: $msg" >&2
      exit 1
      ;;
  esac
done
exit 0
`

// InstallHook writes/updates the pre-receive hook of the bare repo. hookURL is
// the proxy's /admin/hook/pre-receive endpoint.
func InstallHook(dir, hookURL, adminToken string) error {
	hooksDir := filepath.Join(dir, "hooks")
	if err := os.MkdirAll(hooksDir, 0755); err != nil {
		return err
	}
	script := fmt.Sprintf(hookTemplate, shellQuote(adminToken), hookURL)
	p := filepath.Join(hooksDir, "pre-receive")
	if cur, err := os.ReadFile(p); err == nil && string(cur) == script {
		return nil
	}
	if err := os.WriteFile(p, []byte(script), 0755); err != nil {
		return err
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
