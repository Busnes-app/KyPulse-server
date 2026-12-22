package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"time"
)

// What a directory delivery took from a person, as sso_subject_logouts providers. No account has
// one of them, so the back-channel logout fences never read these rows.
const (
	directoryRemoved = "directory-removed"
	directoryDemoted = "directory-demoted"
)

// ssoLoginWindow is how long a sign-in may take from its start to everything it is granted, and
// directoryLoginFence how long a delivery is remembered against sign-ins begun before it. The fence
// is the longer one, so no sign-in outlives it.
const (
	ssoLoginWindow      = 5 * time.Minute
	directoryLoginFence = 10 * time.Minute
)

// ErrLoginExpired refuses a sign-in that took longer than ssoLoginWindow, or began in the future.
var ErrLoginExpired = errors.New("this sign-in took too long")

// ErrRoleWithdrawn refuses administrator to a sign-in begun before a delivery that named the
// person none. Their account is unchanged, and they may sign in with the role it has.
var ErrRoleWithdrawn = errors.New("administrator was withdrawn after this sign-in began")

// ErrDirectoryRemoved refuses a first sign-in of a person the directory removed, whenever it began,
// until a delivery assigns them again. It is the rule an inactive account follows, for a person
// who has none.
var ErrDirectoryRemoved = errors.New("the directory removed this person")

// directoryRemovedKey is the setting that exists while the directory's last delivery removed the
// person, holding when. It belongs to no pairing, so a connector paired again lifts it too.
func directoryRemovedKey(subject string) string {
	hash := sha256.Sum256([]byte(subject))
	return "installer.directory-removed." + hex.EncodeToString(hash[:])
}

// setDirectoryRemoved records or lifts the removal of subject.
func (s *SQLStore) setDirectoryRemoved(ctx context.Context, tx *sql.Tx, subject string, removed bool, now time.Time) error {
	key := directoryRemovedKey(subject)
	if !removed {
		_, err := tx.ExecContext(ctx, s.rebind(`DELETE FROM server_settings WHERE key=?`), key)
		return err
	}
	return s.putDirectorySetting(ctx, tx, key, now.Format(time.RFC3339), now)
}

// databaseNow reads the one clock a sign-in's start and a delivery are dated by, so that no
// replica's or identity provider's clock puts one before the other. SQLite has no clock but its
// process's. A test replaces it.
var databaseNow = func(ctx context.Context, s *SQLStore, q dbtx) (now time.Time, err error) {
	if s.driver != "postgres" {
		return time.Now().UTC(), nil
	}
	// Not now(): that is when the transaction began, before it waited for a lock.
	err = q.QueryRowContext(ctx, `SELECT clock_timestamp()`).Scan(&now)
	return now.UTC(), err
}

// Now is the database's clock.
func (s *SQLStore) Now(ctx context.Context) (time.Time, error) { return databaseNow(ctx, s, s.db) }

// checkLogin refuses a sign-in begun at begun that is no longer, or not yet, inside its window. It
// runs in each transaction that grants something, after the lock, however long the callback took.
func (s *SQLStore) checkLogin(ctx context.Context, tx *sql.Tx, begun time.Time) error {
	now, err := databaseNow(ctx, s, tx)
	if err == nil && (begun.After(now) || now.Sub(begun) >= ssoLoginWindow) {
		err = ErrLoginExpired
	}
	return err
}

// rememberDirectory records that a delivery took what from subject at now, the database's time, and
// prunes its own expired rows.
func (s *SQLStore) rememberDirectory(ctx context.Context, tx *sql.Tx, what, subject string, now time.Time) error {
	if _, err := tx.ExecContext(ctx, s.rebind(`DELETE FROM sso_subject_logouts WHERE provider = ? AND expires_at <= ?`), what, now); err != nil {
		return err
	}
	return s.fenceSubject(ctx, tx, what, subject, now, now.Add(directoryLoginFence))
}

// directoryTook reports whether a delivery took what from subject at or after begun, when the
// sign-in began. The token's iat adds nothing: the token carries this sign-in's nonce, so it was
// issued after begun, by a clock that may be wrong.
func (s *SQLStore) directoryTook(ctx context.Context, tx *sql.Tx, what, subject string, begun time.Time) (bool, error) {
	var cutoff time.Time
	err := tx.QueryRowContext(ctx, s.rebind(`SELECT cutoff FROM sso_subject_logouts WHERE provider = ? AND subject = ?`), what, subject).Scan(&cutoff)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil && !begun.After(cutoff), err
}

// kySignOnSubject is the account's KyIdentity subject, "" for any other account.
func (s *SQLStore) kySignOnSubject(ctx context.Context, tx *sql.Tx, userID string) (string, error) {
	var subject string
	err := tx.QueryRowContext(ctx, s.rebind(`SELECT sso_subject FROM users WHERE id = ? AND sso_provider = 'kysignon'`), userID).Scan(&subject)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return subject, err
}
