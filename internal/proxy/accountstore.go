package proxy

import (
	"database/sql"
	"sort"
	"time"

	"github.com/easydev-org/easy-agent-core/arp"
)

// ARPAccountStore is the persistent arp.AccountStore used by the ARP resource
// service: accounts and their resource lists live in the proxy SQLite DB
// (tables arp_accounts / arp_account_resources), so restarts keep them. This
// is distinct from the proxy's own `accounts`/`subaccounts` tables (which are
// the local gh-CLI identities), even though both model "who can do what".
type ARPAccountStore struct {
	st *Store
}

// NewARPAccountStore wraps the proxy store as an arp.AccountStore.
func NewARPAccountStore(st *Store) *ARPAccountStore {
	_, _ = st.DB.Exec(`CREATE TABLE IF NOT EXISTS arp_accounts (
		account_id TEXT PRIMARY KEY,
		created_at TEXT NOT NULL DEFAULT (datetime('now'))
	)`)
	_, _ = st.DB.Exec(`CREATE TABLE IF NOT EXISTS arp_account_resources (
		account_id TEXT NOT NULL,
		resource_type TEXT NOT NULL,
		resource_id TEXT NOT NULL,
		role TEXT NOT NULL DEFAULT '',
		scope TEXT NOT NULL DEFAULT '',
		expires_at TEXT,
		PRIMARY KEY (account_id, resource_type, resource_id)
	)`)
	return &ARPAccountStore{st: st}
}

func (a *ARPAccountStore) PutAccount(accountID string) arp.Account {
	_, _ = a.st.DB.Exec(`INSERT INTO arp_accounts(account_id) VALUES(?) ON CONFLICT(account_id) DO NOTHING`, accountID)
	acc, _ := a.GetAccount(accountID)
	return acc
}

func (a *ARPAccountStore) GetAccount(accountID string) (arp.Account, bool) {
	var one int
	if err := a.st.DB.QueryRow(`SELECT 1 FROM arp_accounts WHERE account_id=?`, accountID).Scan(&one); err != nil {
		return arp.Account{}, false
	}
	rows, err := a.st.DB.Query(`SELECT resource_type,resource_id,role,scope,expires_at FROM arp_account_resources WHERE account_id=? ORDER BY resource_type,resource_id`, accountID)
	if err != nil {
		return arp.Account{}, true
	}
	defer rows.Close()
	acc := arp.Account{ID: accountID}
	for rows.Next() {
		var b arp.ResourceBinding
		var exp sql.NullString
		if err := rows.Scan(&b.ResourceType, &b.ResourceID, &b.Role, &b.Scope, &exp); err != nil {
			continue
		}
		if exp.Valid && exp.String != "" {
			if t, perr := time.Parse(time.RFC3339, exp.String); perr == nil {
				b.ExpiresAt = &t
			}
		}
		acc.Resources = append(acc.Resources, b)
	}
	return acc, true
}

func (a *ARPAccountStore) PutResource(accountID string, b arp.ResourceBinding) error {
	if b.ResourceType == "" || b.ResourceID == "" {
		return arp.NewError(arp.ErrInvalidArgs, "resource_type and resource_id are required", nil)
	}
	a.PutAccount(accountID)
	var exp any
	if b.ExpiresAt != nil {
		exp = b.ExpiresAt.UTC().Format(time.RFC3339)
	}
	_, err := a.st.DB.Exec(`INSERT INTO arp_account_resources(account_id,resource_type,resource_id,role,scope,expires_at) VALUES(?,?,?,?,?,?)
		ON CONFLICT(account_id,resource_type,resource_id) DO UPDATE SET role=excluded.role, scope=excluded.scope, expires_at=excluded.expires_at`,
		accountID, b.ResourceType, b.ResourceID, b.Role, b.Scope, exp)
	return err
}

func (a *ARPAccountStore) RemoveResource(accountID, resourceType, resourceID string) bool {
	res, err := a.st.DB.Exec(`DELETE FROM arp_account_resources WHERE account_id=? AND resource_type=? AND resource_id=?`, accountID, resourceType, resourceID)
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n > 0
}

func (a *ARPAccountStore) FindResource(accountID, resourceType, resourceID string) (arp.ResourceBinding, bool) {
	var b arp.ResourceBinding
	var exp sql.NullString
	err := a.st.DB.QueryRow(`SELECT resource_type,resource_id,role,scope,expires_at FROM arp_account_resources WHERE account_id=? AND resource_type=? AND resource_id=?`,
		accountID, resourceType, resourceID).Scan(&b.ResourceType, &b.ResourceID, &b.Role, &b.Scope, &exp)
	if err != nil {
		return arp.ResourceBinding{}, false
	}
	if exp.Valid && exp.String != "" {
		if t, perr := time.Parse(time.RFC3339, exp.String); perr == nil {
			b.ExpiresAt = &t
		}
	}
	return b, true
}

func (a *ARPAccountStore) AccountsForResource(resourceType, resourceID string) []string {
	rows, err := a.st.DB.Query(`SELECT account_id FROM arp_account_resources WHERE resource_type=? AND resource_id=? ORDER BY account_id`, resourceType, resourceID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			out = append(out, id)
		}
	}
	return out
}

// AccountsForResourceWithRoles returns the accounts holding the resource whose
// role is in roles (roles empty = all accounts). Used by the event dispatcher
// to publish an event only to the accounts matching the role event set.
func (a *ARPAccountStore) AccountsForResourceWithRoles(resourceType, resourceID string, roles []string) []string {
	if len(roles) == 0 {
		return a.AccountsForResource(resourceType, resourceID)
	}
	rows, err := a.st.DB.Query(`SELECT account_id,role,expires_at FROM arp_account_resources WHERE resource_type=? AND resource_id=? ORDER BY account_id`, resourceType, resourceID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	want := map[string]bool{}
	for _, r := range roles {
		want[r] = true
	}
	var out []string
	for rows.Next() {
		var id, role string
		var exp sql.NullString
		if rows.Scan(&id, &role, &exp) != nil {
			continue
		}
		if exp.Valid && exp.String != "" {
			if t, perr := time.Parse(time.RFC3339, exp.String); perr == nil && t.Before(time.Now()) {
				continue
			}
		}
		if want[role] {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}
