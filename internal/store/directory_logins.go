package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// What a directory delivery took from a person, as sso_subject_logouts providers. No account has
// one of them, so the back-channel logout fences never read these rows.
const (
	directoryRemoved = "directory-removed"
	directoryDemoted = "directory-demoted"
)

// directoryLoginFence is how long a delivery is remembered against sign-ins begun before it. The
// callback refuses a sign-in older than five minutes, so none outlives it.
const directoryLoginFence = 10 * time.Minute

// ErrRoleWithdrawn refuses administrator to a sign-in begun before a delivery that named the
// person none. Their account is unchanged, and they may sign in with the role it has.
var ErrRoleWithdrawn = errors.New("administrator was withdrawn after this sign-in began")

// rememberDirectory records that a delivery took what from subject at now, and prunes expired rows.
func (s *SQLStore) rememberDirectory(ctx context.Context, tx *sql.Tx, what, subject string, now time.Time) error {
	if _, err := tx.ExecContext(ctx, s.rebind(`DELETE FROM sso_subject_logouts WHERE expires_at <= ?`), now); err != nil {
		return err
	}
	return s.fenceSubject(ctx, tx, what, subject, now, now.Add(directoryLoginFence))
}

// directoryTook reports whether a delivery took what from subject at or after begun, when the
// sign-in began: the earlier of its start here and its token's iat. A zero begun is before any.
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
