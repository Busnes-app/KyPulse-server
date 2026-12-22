package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/Busnes-app/ky-primitives/applysetup"
)

// DirectoryUpdate is one verified KyIdentity suite-directory delivery about one person.
// Pairing identifies the connector that signed it. Revision is that connector's monotonic
// per-resource revision, which starts again with a new pairing; Digest binds its body. RolesSent is
// false when the body named no roles at all, which says nothing about them. Provisions is
// whether a sign-in creates an account for a person KyPulse does not know.
type DirectoryUpdate struct {
	Pairing, Issuer, Subject, Event, Digest string
	Revision                                uint64
	Assigned, Admin, RolesSent, Provisions  bool
}

// directoryFence is the last delivery applied.
type directoryFence struct {
	Revision uint64 `json:"revision"`
	Digest   string `json:"digest"`
}

// ErrOlderVersionRunning is temporary: an earlier version applied a delivery after this one started,
// so the two would undo each other's. Nothing was changed. It ends when every older instance is
// stopped and this one is restarted (AdoptDirectoryFences).
var ErrOlderVersionRunning = errors.New("an older version is running on this database")

// ErrDirectoryRefused covers a conflicting installer identity, a person no sign-in could create,
// an unsupported event or a stale/conflicting revision. The sender keeps the event and an
// operator resolves it.
var ErrDirectoryRefused = errors.New("directory update refused")

// directoryRowsAffected reads the users update's count; a test replaces it to make the read fail.
var directoryRowsAffected = sql.Result.RowsAffected

type directoryAccount struct{ id, role, status string }

// ApplyDirectory applies one delivery to the KyIdentity account of its subject, in one
// transaction. Unavailable (unassigned, deactivated, deleted, or an installer-owned admin whose
// roles no longer name admin) deactivates it and ends its sessions and pending MFA challenges;
// assigned makes it active again. An assigned installer-owned admin without roles in the body stays
// as it is, active or inactive. An admin the delivery no longer names admin becomes a viewer and is
// signed out, unless the installer owns the account, whose role never changes. A delivery never
// grants admin: the next sign-in does. A person without an account needs nothing now, but the
// revision is kept, and a removal is too: no sign-in creates one until a delivery assigns the
// person again (ErrDirectoryRemoved). A sign-in begun before the delivery never brings back what it took: after a
// removal it is refused, and after one that names no admin it signs in as a viewer at most
// (rememberDirectory).
func (s *SQLStore) ApplyDirectory(ctx context.Context, u DirectoryUpdate) error {
	switch u.Event {
	case "user.created", "user.updated", "user.deactivated", "user.deleted":
	default:
		return ErrDirectoryRefused
	}
	// Accounts detached by settleSubject have no subject; an empty one must never name them.
	if u.Pairing == "" || u.Subject == "" || u.Revision == 0 || len(u.Digest) != 64 {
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
	a := directoryAccount{} // the unique index allows one; its id stays "" when there is none
	err = tx.QueryRowContext(ctx, s.rebind(`SELECT id,role,status FROM users WHERE sso_provider='kysignon' AND sso_subject=?`), u.Subject).Scan(&a.id, &a.role, &a.status)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	owned, err := s.directoryOwned(ctx, tx, u, a.id)
	if err != nil {
		return err
	}
	if owned != nil {
		if raw, err := s.directorySetting(ctx, tx, earlierFenceKey(owned.UserID)); err != nil {
			return err
		} else if raw != "" {
			return ErrOlderVersionRunning
		}
	}
	// Each pairing counts for itself: a connector paired again starts at revision 1, and its
	// removals must not wait until it passes the old one.
	fenceKey := directoryFenceKey(u.Pairing, u.Issuer, u.Subject)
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
	now, err := databaseNow(ctx, s, tx)
	if err != nil {
		return err
	}
	assigned := u.Assigned && u.Event != "user.deactivated" && u.Event != "user.deleted"
	ownedAdmin := owned != nil && owned.Role == RoleAdmin
	removed := !assigned || ownedAdmin && u.RolesSent && !u.Admin
	// Without roles the body does not say whether the installer's admin is still one. Their status
	// is that answer, so it stays: neither a removal nor the end of one.
	unsaid := !removed && ownedAdmin && !u.Admin
	want := a
	switch {
	case a.id == "" && assigned && !u.Provisions:
		return ErrDirectoryRefused
	case a.id == "", unsaid:
	case removed:
		want.status = "inactive"
	default:
		want.status = "active"
		if owned == nil && u.RolesSent && !u.Admin {
			want.role = RoleViewer
		}
	}
	if !unsaid {
		if err = s.setDirectoryRemoved(ctx, tx, u.Subject, removed, now); err != nil {
			return err
		}
	}
	if removed {
		if err = s.rememberDirectory(ctx, tx, directoryRemoved, u.Subject, now); err != nil {
			return err
		}
	}
	// Also when the account is no admin now: a sign-in under way may hold a token that says so.
	if u.RolesSent && !u.Admin {
		if err = s.rememberDirectory(ctx, tx, directoryDemoted, u.Subject, now); err != nil {
			return err
		}
	}
	changed := want != a || owned != nil // an installer-owned identity's every delivery is audited
	if changed {
		if err = s.setDirectoryAccount(ctx, tx, a, want, now); err != nil {
			return err
		}
	}
	fence, _ := json.Marshal(directoryFence{u.Revision, u.Digest})
	if err = s.putDirectorySetting(ctx, tx, fenceKey, string(fence), now); err != nil {
		return err
	}
	if !changed {
		return tx.Commit()
	}
	action, details := "sso.directory_applied", u.Event
	if owned != nil {
		action = "installer.directory_applied"
	}
	if want.role != a.role {
		details += " role=" + want.role
	}
	finish, err := s.audit.append(ctx, tx, &AuditRecord{UserID: a.id, Action: action, Resource: want.status, Details: details, IPAddress: "directory", CreatedAt: now})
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

// directoryFenceKey is the setting that holds the person's fence for one pairing. It is under
// "installer.", which the settings route never returns.
func directoryFenceKey(pairing, issuer, subject string) string {
	hash := sha256.Sum256([]byte(pairing + "\x00" + issuer + "\x00" + subject))
	return "installer.directory." + hex.EncodeToString(hash[:])
}

// earlierFenceKey is the one fence row of an installer-owned identity in versions before pairings
// had their own.
func earlierFenceKey(userID string) string { return "installer.directory." + userID }

// earlierPairingKey is the setting that names the pairing the earlier versions' fence rows belong
// to. It holds DirectoryUpdate.Pairing, which is not the signing secret.
const earlierPairingKey = "installer.directory-earlier-pairing"

// AdoptDirectoryFences runs at each start, before any delivery, and takes over the fence rows of an
// earlier version: each becomes the floor of the pairing it belongs to, unless that pairing is
// already past it, and the old row is deleted. Afterwards it finds nothing, so a row that appears
// later was written by an older instance still running (ErrOlderVersionRunning).
//
// The rows name no pairing. The first start records pairing, the one in effect then, whether or not
// it finds rows, and every later row is given to that one: an older instance left running still has
// its secret, also when this version has been paired again since. Given to the new pairing, whose
// revisions start at 1, the row would refuse its removals. Instances starting together take the
// lock in turn.
func (s *SQLStore) AdoptDirectoryFences(ctx context.Context, pairing string) error {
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
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// SQLite has no such lock: this write takes the database's before the first read, so a second
	// instance waits here instead of failing on a snapshot gone stale.
	if _, err := tx.ExecContext(ctx, s.rebind(`UPDATE server_settings SET key=key WHERE key=?`), InstallerConfigKey); err != nil {
		return err
	}
	recorded, err := s.directorySetting(ctx, tx, earlierPairingKey)
	if err != nil {
		return err
	}
	if recorded != "" {
		pairing = recorded
	} else if err := s.putDirectorySetting(ctx, tx, earlierPairingKey, pairing, time.Now().UTC()); err != nil {
		return err
	}
	owned, err := s.users.installerAccounts(ctx, tx)
	if err != nil {
		return err
	}
	for id, identity := range owned {
		raw, err := s.directorySetting(ctx, tx, earlierFenceKey(id))
		if err != nil {
			return err
		}
		if raw == "" {
			continue
		}
		key := directoryFenceKey(pairing, identity.Issuer, identity.Subject)
		current, err := s.directorySetting(ctx, tx, key)
		if err != nil {
			return err
		}
		var earlier, last directoryFence
		if err := json.Unmarshal([]byte(raw), &earlier); err != nil {
			return err
		}
		if current != "" {
			if err := json.Unmarshal([]byte(current), &last); err != nil {
				return err
			}
		}
		if earlier.Revision > last.Revision {
			if err := s.putDirectorySetting(ctx, tx, key, raw, time.Now().UTC()); err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, s.rebind(`DELETE FROM server_settings WHERE key=?`), earlierFenceKey(id)); err != nil {
			return err
		}
	}
	return tx.Commit()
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

func (s *SQLStore) putDirectorySetting(ctx context.Context, tx *sql.Tx, key, value string, now time.Time) error {
	_, err := tx.ExecContext(ctx, s.rebind(`INSERT INTO server_settings(key,value,updated_at) VALUES(?,?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value,updated_at=excluded.updated_at`), key, value, now)
	return err
}

// directoryOwned returns the installer's record of the person, nil when it holds none. A record
// that does not match the installer's setup or the person's account is refused.
func (s *SQLStore) directoryOwned(ctx context.Context, tx *sql.Tx, u DirectoryUpdate, accountID string) (*installerIdentity, error) {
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
	if cfg.SSO == nil || cfg.SSO.IssuerURL != u.Issuer || owned.SetupID != cfg.SetupID || owned.Issuer != u.Issuer || owned.Subject != u.Subject || owned.UserID != accountID {
		return nil, ErrDirectoryRefused
	}
	return &owned, nil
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
