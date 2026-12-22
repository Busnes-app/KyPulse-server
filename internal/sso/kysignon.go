package sso

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/Busnes-app/kypulse-server/internal/config"
	"github.com/Busnes-app/kypulse-server/internal/crypto"
	"github.com/Busnes-app/kypulse-server/internal/store"
	"golang.org/x/oauth2"
)

// KySignOnClient manages interactions with the central KySignOn identity provider.
type KySignOnClient struct {
	config config.SSOConfig
	store  store.Store
	flow   *oauthFlow
	mu     sync.Mutex
	seen   map[[32]byte]syncSeen // sync body hash -> its window and whether it was applied
	// applyMu serialises applying deliveries, so the stored per-subject order and the account
	// change it guards cannot interleave within this process.
	applyMu sync.Mutex
	now     func() time.Time // time.Now; tests replace it
	// beforeApply, when set by a test, runs once a delivery is reserved and before it applies.
	beforeApply func()
}

// syncSeen is one remembered delivery: until is the end of its timestamp window, applied says
// it was applied (a repeat is acknowledged), otherwise it is being applied now.
type syncSeen struct {
	until   time.Time
	applied bool
}

// Answers HandleSyncWebhook gives besides a store error, which leaves nothing saved and is
// worth retrying. ErrSyncRefused: the delivery is not one to apply (signature, secret,
// timestamp, payload) and a retry of it will not change that. ErrSyncBusy: the same delivery is
// being applied now, or too many are remembered; retry later.
var (
	ErrSyncRefused = errors.New("directory delivery refused")
	ErrSyncBusy    = errors.New("directory delivery busy")
)

// errSyncApplied is a repeat of a delivery already applied; HandleSyncWebhook acknowledges it.
var errSyncApplied = errors.New("directory delivery already applied")

// ErrSyncInvalid is a correctly signed delivery whose payload cannot be read.
var ErrSyncInvalid = errors.New("invalid directory delivery payload")

func syncRefused(why string) error { return fmt.Errorf("%w: %s", ErrSyncRefused, why) }

func NewKySignOnClient(cfg config.SSOConfig, st store.Store) *KySignOnClient {
	return &KySignOnClient{
		config: cfg,
		store:  st,
		flow:   newOAuthFlow(cfg.KySignOnIssuer, cfg.KySignOnClientID, cfg.KySignOnSecret),
		seen:   make(map[[32]byte]syncSeen),
		now:    time.Now,
	}
}

// BuildAuthURL generates the authorization code URL with PKCE for KySignOn.
func (k *KySignOnClient) BuildAuthURL(ctx context.Context, redirectURI, state, verifier, nonce string) (string, error) {
	return k.flow.authCodeURL(ctx, redirectURI, state, verifier, nonce)
}

// BuildStepUpAuthURL is BuildAuthURL asking KyIdentity to check the user's credentials
// again (max_age=0, prompt=login), so the ID token's auth_time proves presence.
func (k *KySignOnClient) BuildStepUpAuthURL(ctx context.Context, redirectURI, state, verifier, nonce string) (string, error) {
	return k.flow.authCodeURL(ctx, redirectURI, state, verifier, nonce, oauth2.SetAuthURLParam("max_age", "0"), oauth2.SetAuthURLParam("prompt", "login"))
}

// ExchangeCode exchanges the authorization code and verifier for identity claims.
func (k *KySignOnClient) ExchangeCode(ctx context.Context, code, verifier, redirectURI, expectedNonce string) (*IdentityClaims, error) {
	claims, err := k.flow.exchange(ctx, code, verifier, redirectURI, expectedNonce)
	if err != nil {
		return nil, err
	}
	claims.Provider = "kysignon"
	return claims, nil
}

// VerifyLogoutToken verifies a back-channel logout token signed by KySignOn for this client.
func (k *KySignOnClient) VerifyLogoutToken(ctx context.Context, raw string) (*LogoutClaims, error) {
	return k.flow.verifyLogout(ctx, raw)
}

// KySignOnSyncPayload defines the schema received during automatic directory replication webhooks.
type KySignOnSyncPayload struct {
	Event       string `json:"event"` // "user.created", "user.updated", "user.deactivated", "user.deleted"
	ID          string `json:"id"`
	Username    string `json:"username"`
	Email       string `json:"email"`
	DisplayName string `json:"display_name"`
	Role        string `json:"role"`
	Status      string `json:"status"`
	Timestamp   int64  `json:"timestamp"`
}

// HandleSyncWebhook processes inbound HMAC-SHA256 signed user updates from KySignOn server.
func (k *KySignOnClient) HandleSyncWebhook(ctx context.Context, body []byte, signature string) error {
	if len(k.config.KySignOnHMACSecret) < crypto.MinHMACKeyBytes {
		return syncRefused(fmt.Sprintf("webhook HMAC secret must contain at least %d bytes", crypto.MinHMACKeyBytes))
	}

	if !crypto.VerifyHMACSHA256(body, k.config.KySignOnHMACSecret, signature) {
		return syncRefused("invalid webhook signature")
	}

	var payload KySignOnSyncPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		return fmt.Errorf("%w: %w", ErrSyncInvalid, err)
	}
	sent := time.Unix(payload.Timestamp, 0)
	if payload.Timestamp == 0 || k.now().Sub(sent).Abs() > syncWindow {
		return syncRefused("webhook timestamp is missing or expired")
	}
	// The payload carries no event ID, so the signed body itself is the replay key. A repeat of
	// a delivery already applied is acknowledged without applying it again; one still being
	// applied is busy.
	key := sha256.Sum256(body)
	if err := k.reserve(key, sent.Add(syncWindow)); errors.Is(err, errSyncApplied) {
		return nil
	} else if err != nil {
		return err
	}
	if k.beforeApply != nil {
		k.beforeApply()
	}
	k.applyMu.Lock()
	defer k.applyMu.Unlock()
	// Judge the window again now the lock is held, with the same clock reading that prunes:
	// a delivery that queued past its window could otherwise prune a newer fence and apply.
	now := k.now()
	if now.Sub(sent) > syncWindow {
		k.release(key)
		return syncRefused("webhook timestamp is missing or expired")
	}
	// The order is stored in the same transaction as the change: a failed apply leaves
	// neither, so the provider's retry of the same delivery does the whole change, while an
	// older delivery changes nothing.
	order := store.DirectoryChange{Provider: "kysignon", Subject: payload.ID, At: payload.Timestamp, Floor: now.Add(-syncWindow).Unix()}
	if err := k.applySync(ctx, payload, order); err != nil {
		k.release(key) // a failed delivery may be retried
		return err
	}
	k.applied(key)
	return nil
}

// syncWindow is how far a webhook timestamp may drift; syncSeenCap bounds the replay set.
// Only a correctly signed body is recorded, so only the identity provider can fill it, and
// a full set refuses rather than forgets.
const (
	syncWindow  = 5 * time.Minute
	syncSeenCap = 10000
)

func (k *KySignOnClient) reserve(key [32]byte, until time.Time) error {
	now := time.Now()
	k.mu.Lock()
	defer k.mu.Unlock()
	if seen, dup := k.seen[key]; dup {
		if seen.applied {
			return errSyncApplied
		}
		return fmt.Errorf("%w: this delivery is being applied", ErrSyncBusy)
	}
	if len(k.seen) >= syncSeenCap {
		for h, seen := range k.seen {
			if now.After(seen.until) {
				delete(k.seen, h)
			}
		}
		if len(k.seen) >= syncSeenCap {
			return fmt.Errorf("%w: too many webhook deliveries", ErrSyncBusy)
		}
	}
	k.seen[key] = syncSeen{until: until}
	return nil
}

func (k *KySignOnClient) applied(key [32]byte) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if seen, ok := k.seen[key]; ok {
		seen.applied = true
		k.seen[key] = seen
	}
}

func (k *KySignOnClient) release(key [32]byte) {
	k.mu.Lock()
	defer k.mu.Unlock()
	delete(k.seen, key)
}

// applySync turns payload into one directory change (order is its ordering) and applies it.
// A superseded delivery is acknowledged and changes nothing.
func (k *KySignOnClient) applySync(ctx context.Context, payload KySignOnSyncPayload, order store.DirectoryChange) error {
	// The installer directory governs installer-owned identities: this legacy format may
	// end their access, but never promote, rename, reactivate or delete them.
	_, err := k.store.Settings().GetSetting(ctx, store.InstallerUserKey(k.config.KySignOnIssuer, payload.ID))
	switch {
	case err == nil && (payload.Event == "user.deactivated" || payload.Event == "user.deleted" || payload.Status != "" && payload.Status != "active"):
		payload.Event = "user.deactivated"
	case err == nil:
		payload.Event = "" // record the order only
	case !errors.Is(err, store.ErrNotFound):
		return err
	}
	change := order
	change.Removal = payload.Event == "user.deactivated" || payload.Event == "user.deleted" || payload.Status != "" && payload.Status != "active"
	switch payload.Event {
	case "user.created", "user.updated", "user.deactivated", "user.deleted":
		existing, err := k.store.Users().GetUserBySSO(ctx, "kysignon", payload.ID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		switch {
		case existing == nil && (payload.Event == "user.deactivated" || payload.Event == "user.deleted"):
			// The user might not exist locally: only the order is recorded.
		case payload.Event == "user.deleted":
			change.DeleteID = existing.ID
		case existing == nil:
			status := payload.Status
			if status == "" {
				status = "active"
			}
			change.Create = &store.User{
				ID:          fmt.Sprintf("usr_%s", crypto.RandomHex(12)),
				Username:    payload.Username,
				Email:       payload.Email,
				DisplayName: payload.DisplayName,
				Role:        RoleFor(payload.Role),
				Status:      status,
				SSOProvider: "kysignon",
				SSOSubject:  payload.ID,
			}
		default:
			change.PrevRole, change.PrevStatus = existing.Role, existing.Status
			updated := *existing
			if payload.Event == "user.deactivated" {
				updated.Status = "inactive"
			} else {
				updated.Username = payload.Username
				updated.Email = payload.Email
				updated.DisplayName = payload.DisplayName
				updated.Role = RoleFor(payload.Role)
				updated.Status = payload.Status
				if updated.Status == "" {
					updated.Status = "active"
				}
			}
			change.Update = &updated
		}
	}
	_, err = k.store.Users().ApplyDirectoryChange(ctx, change)
	return err
}
