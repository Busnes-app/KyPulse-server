package store

import (
	"context"
	"errors"
	"github.com/Busnes-app/ky-primitives/applysetup"
	"github.com/Busnes-app/kypulse-server/internal/config"
	"time"
)

var (
	ErrNotFound       = errors.New("record not found")
	ErrAlreadyExists  = errors.New("record already exists")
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
	ApplyDirectory(context.Context, DirectoryUpdate) error
	AdoptDirectoryFences(ctx context.Context, pairing string) error
	// Now is the database's clock, by which a sign-in's start is dated.
	Now(context.Context) (time.Time, error)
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
	// ErrRoleWithdrawn when to is admin and the sign-in began at or before a directory delivery
	// that named the person none; ErrLoginExpired when it is too old.
	ChangeRole(ctx context.Context, userID, from, to string, begun time.Time) error
	// CreateSSOUser is CreateUser for a sign-in begun at begun. ErrDirectoryRemoved while the
	// directory's last delivery removed the person; ErrSSOSessionEnded when one did since begun and
	// they are assigned again; ErrLoginExpired when the sign-in is too old. A delivery that named
	// them no admin since makes them a viewer.
	CreateSSOUser(ctx context.Context, u *User, begun time.Time) error
	ResetAdminPassword(ctx context.Context, userID, newHash string) error
	CompletePasswordChange(ctx context.Context, userID, oldHash, newHash, ip string) error
	DeleteUser(ctx context.Context, id string) error
	ListUsers(ctx context.Context, offset, limit int, search string) ([]*User, int, error)
	CountUsers(ctx context.Context) (int, error)
}

// SessionStore defines repository operations for active login sessions.
type SessionStore interface {
	// CreateSession inserts s only while the account still has exactly the expected credentials
	// (password hash, active, and the TOTP state the sign-in checked); ErrNotFound otherwise.
	// ErrSSOSessionEnded when the provider ended the login, or the directory removed the person
	// at or after s.Begun, even if it has assigned them again. ErrLoginExpired when that is too old.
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
