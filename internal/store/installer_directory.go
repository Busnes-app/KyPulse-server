package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Busnes-app/ky-primitives/applysetup"
)

// DirectoryUpdate is one verified KyIdentity suite-directory delivery about one person.
// Revision is the sender's monotonic per-resource revision; Digest binds its body. RolesSent is
// false when the body named no roles at all, which says nothing about them. Provisions is
// whether a sign-in creates an account for a person KyPulse does not know.
type DirectoryUpdate struct {
	Issuer, Subject, Event, Digest string
	Revision                       uint64
	Assigned, Admin, RolesSent     bool
	Provisions                     bool
}

type directoryFence struct {
	Revision uint64 `json:"revision"`
	Digest   string `json:"digest"`
}

// ErrDirectoryRefused covers a conflicting installer identity, a person no sign-in could create,
// an unsupported event or a stale/conflicting revision. The sender keeps the event and an
// operator resolves it.
var ErrDirectoryRefused = errors.New("directory update refused")

// directoryRowsAffected reads the users update's count; a test replaces it to make the read fail.
var directoryRowsAffected = sql.Result.RowsAffected

// directoryLoginFence is how long a removal refuses logins of a person without an account, and
// directoryClockLeeway how far KyIdentity's clock may be ahead when it stamped such a login.
const (
	directoryLoginFence  = 10 * time.Minute
	directoryClockLeeway = time.Minute
)

type directoryAccount struct{ id, role, status string }

// ApplyDirectory applies one delivery to every KyIdentity account of its subject, in one
// transaction. Unavailable (unassigned, deactivated, deleted, or an installer-owned admin without
// the admin role) deactivates them and ends their sessions and pending MFA challenges; assigned
// makes them active again. An admin the delivery no longer names admin becomes a viewer and is
// signed out, unless the installer owns the account, whose role never changes. A delivery never
// grants admin: the next sign-in does. A person without an account needs nothing now, but the
// revision is kept, and a removal also refuses a login already in flight.
func (s *SQLStore) ApplyDirectory(ctx context.Context, u DirectoryUpdate) error {
	switch u.Event {
	case "user.created", "user.updated", "user.deactivated", "user.deleted":
	default:
		return ErrDirectoryRefused
	}
	if u.Revision == 0 || len(u.Digest) != 64 {
		return ErrDirectoryRefused
	}
	// CreateUser holds this lock while it adds an account. Taken before the snapshot exists, it
	// leaves no first login this delivery neither sees nor fences.
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	unlock, err := s.users.lockUsernamesOn(ctx, conn)
	if err != nil {
		return err
	}
	defer unlock()
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	accounts, err := s.directoryAccounts(ctx, tx, u.Subject)
	if err != nil {
		return err
	}
	owned, err := s.directoryOwned(ctx, tx, u, accounts)
	if err != nil {
		return err
	}
	hash := sha256.Sum256([]byte(u.Issuer + "\x00" + u.Subject))
	// Under "installer.", which the settings route never returns.
	fenceKey := "installer.directory.subject." + hex.EncodeToString(hash[:])
	if owned != nil {
		fenceKey = "installer.directory." + owned.UserID
	}
	raw, err := s.directorySetting(ctx, tx, fenceKey)
	if err != nil {
		return err
	}
	if raw != "" {
		var last directoryFence
		if err = json.Unmarshal([]byte(raw), &last); err != nil {
			return err
		}
		if u.Revision < last.Revision || u.Revision == last.Revision && u.Digest != last.Digest {
			return ErrDirectoryRefused
		}
		if u.Revision == last.Revision {
			return nil // a retry of the delivery already applied
		}
	}
	assigned := u.Assigned && u.Event != "user.deactivated" && u.Event != "user.deleted"
	if len(accounts) == 0 && assigned && !u.Provisions {
		return ErrDirectoryRefused
	}
	now := time.Now().UTC()
	if len(accounts) == 0 && !assigned {
		if err = s.fenceSubject(ctx, tx, "kysignon", u.Subject, now.Add(directoryClockLeeway), now.Add(directoryLoginFence)); err != nil {
			return err
		}
	}
	var changed []string
	status, demoted := "inactive", false
	for _, a := range accounts {
		want := directoryAccount{a.id, a.role, "inactive"}
		mine := owned != nil && owned.UserID == a.id
		switch {
		case !assigned || mine && owned.Role == RoleAdmin && !u.Admin:
		case !mine && u.RolesSent && !u.Admin:
			want.role, want.status = RoleViewer, "active"
		default:
			want.status = "active"
		}
		if want.status == "active" {
			status = "active"
		}
		if want == a && !mine {
			continue
		}
		if err = s.setDirectoryAccount(ctx, tx, a, want, now); err != nil {
			return err
		}
		demoted = demoted || want.role != a.role
		changed = append(changed, a.id)
	}
	fence, _ := json.Marshal(directoryFence{u.Revision, u.Digest})
	if _, err = tx.ExecContext(ctx, s.rebind(`INSERT INTO server_settings(key,value,updated_at) VALUES(?,?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value,updated_at=excluded.updated_at`), fenceKey, string(fence), now); err != nil {
		return err
	}
	if len(changed) == 0 {
		return tx.Commit()
	}
	// The audit chain takes one row per transaction, so accounts sharing a subject share it.
	action, details := "sso.directory_applied", u.Event
	if owned != nil {
		action = "installer.directory_applied"
	}
	if demoted {
		details += " role=" + RoleViewer
	}
	if len(changed) > 1 {
		details += " accounts=" + strings.Join(changed, ",")
	}
	finish, err := s.audit.append(ctx, tx, &AuditRecord{UserID: changed[0], Action: action, Resource: status, Details: details, IPAddress: "directory", CreatedAt: now})
	if err != nil {
		return err
	}
	committed := false
	defer func() { finish(committed) }()
	if err = tx.Commit(); err != nil {
		return err
	}
	committed = true
	return nil
}

// directorySetting reads one setting on tx, "" when it is absent.
func (s *SQLStore) directorySetting(ctx context.Context, tx *sql.Tx, key string) (string, error) {
	var v string
	err := tx.QueryRowContext(ctx, s.rebind(`SELECT value FROM server_settings WHERE key=?`), key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

// directoryAccounts lists the subject's KyIdentity accounts, oldest first. Older installs can
// hold several; all of them follow the directory.
func (s *SQLStore) directoryAccounts(ctx context.Context, tx *sql.Tx, subject string) ([]directoryAccount, error) {
	rows, err := tx.QueryContext(ctx, s.rebind(`SELECT id,role,status FROM users WHERE sso_provider='kysignon' AND sso_subject=? ORDER BY created_at,id`), subject)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []directoryAccount
	for rows.Next() {
		var a directoryAccount
		if err := rows.Scan(&a.id, &a.role, &a.status); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// directoryOwned returns the installer's record of the person, nil when it holds none. A record
// that does not match the installer's setup or an account of the person is refused.
func (s *SQLStore) directoryOwned(ctx context.Context, tx *sql.Tx, u DirectoryUpdate, accounts []directoryAccount) (*installerIdentity, error) {
	raw, err := s.directorySetting(ctx, tx, InstallerUserKey(u.Issuer, u.Subject))
	if err != nil || raw == "" {
		return nil, err
	}
	var owned installerIdentity
	if err = json.Unmarshal([]byte(raw), &owned); err != nil {
		return nil, err
	}
	if raw, err = s.directorySetting(ctx, tx, InstallerConfigKey); err != nil {
		return nil, err
	}
	var cfg applysetup.Common
	if raw != "" {
		if err = json.Unmarshal([]byte(raw), &cfg); err != nil {
			return nil, err
		}
	}
	if cfg.SSO == nil || cfg.SSO.IssuerURL != u.Issuer || owned.SetupID != cfg.SetupID || owned.Issuer != u.Issuer || owned.Subject != u.Subject {
		return nil, ErrDirectoryRefused
	}
	for _, a := range accounts {
		if a.id == owned.UserID {
			return &owned, nil
		}
	}
	return nil, ErrDirectoryRefused
}

// setDirectoryAccount writes the account's role and status. Losing either ends its sessions;
// becoming inactive also ends its pending MFA challenges.
func (s *SQLStore) setDirectoryAccount(ctx context.Context, tx *sql.Tx, was, want directoryAccount, now time.Time) error {
	res, err := tx.ExecContext(ctx, s.rebind(`UPDATE users SET role=?,status=?,updated_at=? WHERE id=?`), want.role, want.status, now, was.id)
	if err != nil {
		return err
	}
	// Neither a count the driver could not read nor one that is not 1 (the row was just read in
	// this transaction) says anything about the delivery: both stay temporary and are retried.
	n, err := directoryRowsAffected(res)
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("directory update changed %d accounts, want 1", n)
	}
	var ends []string
	if want.status != "active" {
		ends = []string{`DELETE FROM sessions WHERE user_id=?`, `DELETE FROM mfa_challenges WHERE user_id=?`}
	} else if want.role != was.role {
		ends = []string{`DELETE FROM sessions WHERE user_id=?`}
	}
	for _, q := range ends {
		if _, err = tx.ExecContext(ctx, s.rebind(q), was.id); err != nil {
			return err
		}
	}
	return nil
}
