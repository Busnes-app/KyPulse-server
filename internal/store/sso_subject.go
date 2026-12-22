package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"time"
)

type ssoSubject struct{ provider, subject string }

// ensureSubjectIndex makes an SSO subject name one account. Installs from before the index can
// hold several; each such subject is settled first, in its own audited transaction, under the lock
// CreateUser takes, so none can appear in between. Every later start finds nothing to do.
func (u *userStore) ensureSubjectIndex(ctx context.Context) error {
	conn, err := u.store.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	unlock, err := u.lockUsernamesOn(ctx, conn)
	if err != nil {
		return err
	}
	defer unlock()
	rows, err := conn.QueryContext(ctx, `SELECT sso_provider, sso_subject FROM users WHERE sso_subject <> '' GROUP BY sso_provider, sso_subject HAVING COUNT(1) > 1`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var shared []ssoSubject
	for rows.Next() {
		var s ssoSubject
		if err := rows.Scan(&s.provider, &s.subject); err != nil {
			return err
		}
		shared = append(shared, s)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, s := range shared {
		if err := u.settleSubject(ctx, conn, s); err != nil {
			return err
		}
	}
	_, err = conn.ExecContext(ctx, `CREATE UNIQUE INDEX IF NOT EXISTS idx_users_sso_subject ON users (sso_provider, sso_subject) WHERE sso_subject <> ''`)
	return err
}

// settleSubject leaves the subject with one account: the installer's, else the oldest, which is
// what sign-in has used. The others keep their row but lose the subject, become inactive and are
// signed out. If any was inactive, the kept one is too: a removal may have reached only that one,
// and KyIdentity's next assignment restores it.
func (u *userStore) settleSubject(ctx context.Context, conn *sql.Conn, subject ssoSubject) error {
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	owned, err := u.installerAccounts(ctx, tx)
	if err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, u.store.rebind(`SELECT id, status FROM users WHERE sso_provider = ? AND sso_subject = ? ORDER BY created_at, id`), subject.provider, subject.subject)
	if err != nil {
		return err
	}
	defer rows.Close()
	var ids []string
	keep, status := 0, "active"
	for rows.Next() {
		var id, st string
		if err := rows.Scan(&id, &st); err != nil {
			return err
		}
		if _, ok := owned[id]; ok {
			keep = len(ids)
		}
		if st != "active" {
			status = "inactive"
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	now := time.Now().UTC()
	var detached []string
	for i, id := range ids {
		sub, st := subject.subject, status
		if i != keep {
			sub, st = "", "inactive"
			detached = append(detached, id)
		}
		if _, err := tx.ExecContext(ctx, u.store.rebind(`UPDATE users SET sso_subject = ?, status = ?, updated_at = ? WHERE id = ?`), sub, st, now, id); err != nil {
			return err
		}
		if st == "active" {
			continue
		}
		for _, q := range []string{`DELETE FROM sessions WHERE user_id = ?`, `DELETE FROM mfa_challenges WHERE user_id = ?`} {
			if _, err := tx.ExecContext(ctx, u.store.rebind(q), id); err != nil {
				return err
			}
		}
	}
	finish, err := u.store.audit.append(ctx, tx, &AuditRecord{UserID: ids[keep], Action: "sso.duplicate_settled", Resource: status, Details: "detached=" + strings.Join(detached, ","), IPAddress: "startup", CreatedAt: now})
	if err != nil {
		return err
	}
	err = tx.Commit()
	finish(err == nil)
	return err
}

// installerAccounts holds the identities the installer owns, by account ID.
func (u *userStore) installerAccounts(ctx context.Context, tx *sql.Tx) (map[string]installerIdentity, error) {
	rows, err := tx.QueryContext(ctx, `SELECT value FROM server_settings WHERE key LIKE 'installer.user.%'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	owned := map[string]installerIdentity{}
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return nil, err
		}
		var identity installerIdentity
		if err := json.Unmarshal([]byte(raw), &identity); err != nil {
			return nil, err
		}
		owned[identity.UserID] = identity
	}
	return owned, rows.Err()
}
