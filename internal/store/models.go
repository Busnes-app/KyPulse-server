package store

import (
	"time"
)

// User represents an identity within the system.
type User struct {
	ID                 string     `json:"id"`
	Username           string     `json:"username"`
	Email              string     `json:"email"`
	DisplayName        string     `json:"display_name"`
	PasswordHash       string     `json:"-"`            // Never serialized to JSON
	Role               string     `json:"role"`         // RoleAdmin or RoleViewer
	Status             string     `json:"status"`       // "active", "suspended", "inactive"
	SSOProvider        string     `json:"sso_provider"` // "local", "kysignon", "oidc", "saml"
	SSOSubject         string     `json:"sso_subject,omitempty"`
	TOTPSecretEnc      string     `json:"-"` // AES-256-GCM encrypted
	TOTPEnabled        bool       `json:"totp_enabled"`
	TOTPLastCounter    int64      `json:"-"` // last RFC 6238 counter accepted; refuses replay inside the skew window
	RecoveryCodesHash  string     `json:"-"` // JSON array of sha256 hashes
	PushDeviceID       string     `json:"push_device_id,omitempty"`
	MustChangePassword bool       `json:"must_change_password"`
	CreatedAt          time.Time  `json:"created_at"`
	UpdatedAt          time.Time  `json:"updated_at"`
	LastLoginAt        *time.Time `json:"last_login_at,omitempty"`
}

// DirectoryChange is one directory delivery for a provider subject, applied by
// UserStore.ApplyDirectoryChange. At and Floor order deliveries per subject (newer At wins; see
// Removal for an equal one); at most one of
// Create, Update and DeleteID is set, and none only records the order.
type DirectoryChange struct {
	Provider, Subject string
	At, Floor         int64
	Create            *User
	// Update writes only the profile (name, email, display name, role, status) and applies
	// while the row still has PrevRole and PrevStatus; a role or status change, or an account
	// left inactive, ends the user's sessions in the same transaction.
	Update               *User
	PrevRole, PrevStatus string
	DeleteID             string
	// Removal says the delivery ends the subject's access (a deactivation or deletion). At an
	// equal At it wins over one that does not, and one that does not cannot undo it.
	Removal bool
}

// Credentials is what a sign-in checked: a session is granted only while the account still
// has exactly these.
type Credentials struct {
	PasswordHash  string
	TOTPEnabled   bool
	TOTPSecretEnc string
}

// Credentials returns the credential state of this snapshot of u.
func (u *User) Credentials() Credentials {
	return Credentials{PasswordHash: u.PasswordHash, TOTPEnabled: u.TOTPEnabled, TOTPSecretEnc: u.TOTPSecretEnc}
}

// Session represents an active authenticated user session.
type Session struct {
	TokenHash string    `json:"token_hash"`
	UserID    string    `json:"user_id"`
	UserAgent string    `json:"user_agent"`
	IPAddress string    `json:"ip_address"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
	// SSOSID is the identity provider's sid for an SSO login; empty for local sign-in.
	SSOSID string `json:"-"`
	// StepUpAt is when a KyIdentity step-up sign-in last checked the user's credentials
	// (the ID token's auth_time); nil for any other sign-in.
	StepUpAt *time.Time `json:"-"`
}

// AuditRecord logs security and operational events with tamper-evident structure.
type AuditRecord struct {
	ID        int64     `json:"id"`
	UserID    string    `json:"user_id"`
	Action    string    `json:"action"` // e.g. "auth.login", "admin.backup_run"
	Resource  string    `json:"resource"`
	Details   string    `json:"details,omitempty"`
	IPAddress string    `json:"ip_address"`
	CreatedAt time.Time `json:"created_at"`
	Seq       uint64    `json:"seq"`  // chain position, 1-based; 0 only on a row written before the chain
	Hash      string    `json:"hash"` // this record's digest; prev_hash is not exposed
}

// ChainStatus is what VerifyChain reports about an intact audit chain.
type ChainStatus struct {
	Count uint64 `json:"count"`
	Head  string `json:"head"`
}

// ChainPlacement is how the store found the audit chain at open. Mode is "new" (empty log),
// "legacy_keyed" (a pre-chain log keyed after migration 6) or "resumed" (the stored tail).
type ChainPlacement struct {
	Mode  string
	Count uint64
	Head  string
}

// Setting represents a durable server-wide key-value configuration entry.
type Setting struct {
	Key       string    `json:"key"`
	Value     string    `json:"value"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Target is a watched app. Track and LastResult are JSON the monitor package owns
// (alerts.Track and poller.Result); the store never decodes them.
type Target struct {
	ID            string     `json:"id"`
	Name          string     `json:"name"`
	URL           string     `json:"url"`
	IntervalSec   int        `json:"interval_sec"`
	Enabled       bool       `json:"enabled"`
	Container     string     `json:"container,omitempty"` // KyYard container link, unused until step 3
	State         string     `json:"state"`               // pending|ok|degraded|down, denormalised from Track
	StateSince    time.Time  `json:"state_since"`
	Cause         string     `json:"cause,omitempty"`
	SilencedUntil *time.Time `json:"silenced_until,omitempty"`
	UntilFixed    bool       `json:"until_fixed"`
	TrackJSON     string     `json:"-"`
	LastResult    string     `json:"last_result"` // poller.Result JSON, "" before the first poll
	LastPolledAt  *time.Time `json:"last_polled_at,omitempty"`
	LastLatencyMS int64      `json:"last_latency_ms"`
	// SNI and AllowLocal configure a TLS-only target (URL tls://host:port). CertTrack is the
	// certificate's alerts.Track JSON, owned by internal/monitor like TrackJSON.
	SNI        string    `json:"sni,omitempty"`
	AllowLocal bool      `json:"allow_local"`
	CertTrack  string    `json:"-"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
}

// TargetEvent is one transition or reminder, the unit the Alerts tab lists.
type TargetEvent struct {
	ID          int64     `json:"id"`
	TargetID    string    `json:"target_id"`
	At          time.Time `json:"at"`
	FromState   string    `json:"from"`
	ToState     string    `json:"to"`
	Cause       string    `json:"cause,omitempty"`
	Reminder    bool      `json:"reminder"`
	Notified    bool      `json:"notified"`
	NotifyError string    `json:"notify_error,omitempty"`
}

// PollUpdate is what one observation writes back.
type PollUpdate struct {
	URL        string // the URL polled; the row is updated only while it is still the target's URL
	PolledAt   time.Time
	LatencyMS  int64
	LastResult string
	TrackJSON  string
	State      string
	StateSince time.Time
	Cause      string
	SNI        string // like URL: the row is updated only while it is still the target's SNI
	CertTrack  string
}
