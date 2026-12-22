package store

import (
	"context"
	"errors"
	"github.com/Busnes-app/ky-primitives/applysetup"
	"github.com/Busnes-app/kypulse-server/internal/config"
	"time"
)

var (
	ErrNotFound      = errors.New("record not found")
	ErrAlreadyExists = errors.New("record already exists")
	// ErrConflict means the row changed since it was read; read it again and retry.
	ErrConflict       = errors.New("record changed since it was read")
	ErrSessionExpired = errors.New("session expired")
	// ErrSSOSessionEnded means the identity provider already ended the login being signed in.
	ErrSSOSessionEnded = errors.New("SSO session already ended")
)

// Roles. A viewer sees status and alerts; an admin sees everything and changes settings.
const (
	RoleAdmin  = "admin"
	RoleViewer = "viewer"
)

// ErrInvalidRole is returned for any role other than RoleAdmin or RoleViewer.
var ErrInvalidRole = errors.New("role must be admin or viewer")

// ErrAuditUnplaceable reports an audit log the store cannot place at open: keyed records with
// no anchor, an anchor counting more records than exist, or a tail that is not the anchor's.
var ErrAuditUnplaceable = errors.New("audit log cannot be placed against its anchor")

func validRole(role string) bool { return role == RoleAdmin || role == RoleViewer }

// Store defines the unified storage contract implemented across SQLite, PostgreSQL, and MySQL.
type Store interface {
	ApplyInstaller(context.Context, config.InstallerBundle, bool) (applysetup.Report, error)
	ApplyInstallerDirectory(context.Context, DirectoryUpdate) error
	Users() UserStore
	Sessions() SessionStore
	Audit() AuditStore
	Settings() SettingsStore
	Targets() TargetStore
	Logs() LogStore
	Sources() SourceStore

	Driver() string
	Ping(ctx context.Context) error
	Close() error
}

// UserStore defines repository operations for accounts.
type UserStore interface {
	CreateUser(ctx context.Context, u *User) error
	GetUserByID(ctx context.Context, id string) (*User, error)
	GetUserByUsername(ctx context.Context, username string) (*User, error)
	GetUserByEmail(ctx context.Context, email string) (*User, error)
	GetUserBySSO(ctx context.Context, provider, subject string) (*User, error)
	// UpdateUser returns ErrAlreadyExists when a changed username is a case variant of
	// another user's.
	UpdateUser(ctx context.Context, u *User) error
	// UsernameClashes lists pairs of usernames that differ only in case. While any exist
	// the case-insensitive unique index is not created; cmd/server logs them at start.
	UsernameClashes(ctx context.Context) ([][]string, error)
	// ChangeRole moves an active user from one role to another and deletes all of the
	// user's sessions in one transaction. ErrAlreadyExists when the row moved on meanwhile
	// (another role, or no longer active), so a concurrent deactivation is never undone.
	ChangeRole(ctx context.Context, userID, from, to string) error
	ResetAdminPassword(ctx context.Context, userID, newHash string) error
	CompletePasswordChange(ctx context.Context, userID, oldHash, newHash, ip string) error
	DeleteUser(ctx context.Context, id string) error
	// ApplyDirectoryChange records c.At (unix seconds) as the subject's newest directory
	// delivery and applies c's write in the same transaction, after forgetting order entries
	// older than c.Floor. It reports false and writes nothing when a newer delivery was already
	// recorded, or an equal one that ended access while this one does not; otherwise an equal
	// one is accepted, so a retry of the same delivery applies. The update returns ErrConflict
	// when the row moved on since it was read. Any error rolls back the order and the write
	// together.
	ApplyDirectoryChange(ctx context.Context, c DirectoryChange) (bool, error)
	ListUsers(ctx context.Context, offset, limit int, search string) ([]*User, int, error)
	CountUsers(ctx context.Context) (int, error)
}

// SessionStore defines repository operations for active login sessions.
type SessionStore interface {
	// CreateSession inserts s only while the account still has exactly the expected credentials
	// (password hash, active, and the TOTP state the sign-in checked); ErrNotFound otherwise.
	CreateSession(ctx context.Context, s *Session, expected Credentials) error
	GetSession(ctx context.Context, tokenHash string) (*Session, error)
	DeleteSession(ctx context.Context, tokenHash string) error
	// DeleteSessions ends every listed session in one statement: all of them or none.
	DeleteSessions(ctx context.Context, tokenHashes ...string) error
	DeleteUserSessions(ctx context.Context, userID string) error
	// EndSSOSubject ends the provider subject's sessions whose credentials were verified
	// before cutoff and fences that subject's earlier logins until fenceUntil.
	EndSSOSubject(ctx context.Context, provider, subject string, cutoff, fenceUntil time.Time) error
	// EndSSOSession ends every session of an SSO login and fences its sid until fenceUntil.
	EndSSOSession(ctx context.Context, sid string, fenceUntil time.Time) error
	CleanExpiredSessions(ctx context.Context) error
}

// AuditStore logs security events as links of a keyed hash chain.
type AuditStore interface {
	LogAudit(ctx context.Context, r *AuditRecord) error
	ListAuditRecords(ctx context.Context, offset, limit int) ([]*AuditRecord, int, error)
	// VerifyChain walks every record against the anchor. It never writes.
	VerifyChain(ctx context.Context) (ChainStatus, error)
	// Ready reports whether the next append can chain onto the stored tail.
	Ready(ctx context.Context) error
	// Placement is how the chain was found at open.
	Placement() ChainPlacement
}

// SettingsStore handles persistent key-value configuration.
type SettingsStore interface {
	GetSetting(ctx context.Context, key string) (string, error)
	SetSetting(ctx context.Context, key, val string) error
	DeleteSetting(ctx context.Context, key string) error
	GetAllSettings(ctx context.Context) (map[string]string, error)
}

// TargetStore handles watched apps and their state transition events.
type TargetStore interface {
	CreateTarget(ctx context.Context, t *Target) error // ErrAlreadyExists on a duplicate name
	GetTarget(ctx context.Context, id string) (*Target, error)
	ListTargets(ctx context.Context) ([]*Target, error) // ordered by name
	UpdateTarget(ctx context.Context, t *Target) error  // name, url, interval, enabled, container; a new url resets health
	DeleteTarget(ctx context.Context, id string) error  // cascades events
	RecordPoll(ctx context.Context, id string, u PollUpdate) error
	SetSilence(ctx context.Context, id string, until *time.Time, untilFixed bool) error // nil until and false clear it
	ClearUntilFixed(ctx context.Context, id string) error                               // only while until_fixed and no timed silence
	RecordEvent(ctx context.Context, e *TargetEvent) error                              // sets e.ID
	SetEventNotified(ctx context.Context, id int64, notified bool, notifyError string) error
	NextOffboardingAlert(ctx context.Context) (*TargetEvent, error)                                     // oldest pending; ErrNotFound when empty
	ListEvents(ctx context.Context, targetID string, beforeID int64, limit int) ([]*TargetEvent, error) // targetID "" = all; newest id first; beforeID 0 = from the newest
	PruneEvents(ctx context.Context, before time.Time) error                                            // keeps pending offboarding alerts
	TransitionsSince(ctx context.Context, since time.Time) ([]*TargetEvent, error)                      // every target, oldest first
}
