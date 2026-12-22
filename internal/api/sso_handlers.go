package api

import (
	"context"
	"crypto/hmac"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Busnes-app/ky-primitives/logging"
	"github.com/Busnes-app/ky-primitives/syncauth"
	"github.com/Busnes-app/kypulse-server/internal/crypto"
	"github.com/Busnes-app/kypulse-server/internal/sso"
	"github.com/Busnes-app/kypulse-server/internal/store"
	"golang.org/x/oauth2"
)

var evSSOFailed = logging.DeclareEvent("sso_failed", "SSO sign-in failed", slog.LevelWarn)

// ssoOn is the one rule for KySignOn sign-in: enabled and an issuer set. The login page
// offers the button on the same rule, and both sign-in routes refuse without it.
func (s *Server) ssoOn() bool {
	return s.config.SSO.Enabled && s.config.SSO.KySignOnIssuer != ""
}

func (s *Server) handleKySignOnLogin(w http.ResponseWriter, r *http.Request) {
	if !s.ssoOn() {
		s.writeError(w, http.StatusNotFound, "SSO is not enabled")
		return
	}
	state := crypto.RandomHex(16)
	nonce := crypto.RandomHex(16)
	verifier := oauth2.GenerateVerifier()

	redirectURI := s.config.Server.AppURL + ssoCallbackPath
	build := s.kysignon.BuildAuthURL
	stepUp := r.URL.Query().Get("step_up") == "1"
	if stepUp {
		// KyIdentity must check the credentials again; the callback then needs an auth_time
		// from after this moment, carried in a cookie MACed to this login's state.
		build = s.kysignon.BuildStepUpAuthURL
		started := strconv.FormatInt(time.Now().Unix(), 10)
		s.setSSOCookie(w, "ky_stepup_"+state, started+"."+s.stepUpMAC(state, started), 300)
	}
	authURL, err := build(r.Context(), redirectURI, state, verifier, nonce)
	if err != nil {
		s.lg.Log(r.Context(), evSSOFailed, logging.Err(err))
		s.writeError(w, http.StatusBadRequest, "SSO is unavailable")
		return
	}

	begun, err := s.store.Now(r.Context())
	if err != nil {
		s.lg.Log(r.Context(), evSSOFailed, logging.Err(err))
		s.writeError(w, http.StatusServiceUnavailable, "SSO is unavailable")
		return
	}

	// Verifier and nonce live in short-lived cookies only the callback receives.
	s.setSSOCookie(w, "ky_pkce_"+state, verifier, 300)
	s.setSSOCookie(w, "ky_nonce_"+state, s.ssoLoginProof(state, nonce, begun), 300)

	http.Redirect(w, r, authURL, http.StatusFound)
}

// ssoLoginProof is the nonce cookie of a sign-in begun at begun: the nonce, that time on the
// database's clock and a MAC over both and the state. Without the MAC the browser could move the
// start past a directory delivery. The store refuses a start too long ago when it grants something.
func (s *Server) ssoLoginProof(state, nonce string, begun time.Time) string {
	value := nonce + "." + strconv.FormatInt(begun.UnixMicro(), 10)
	return value + "." + s.ssoLoginMAC(state, value)
}

func (s *Server) ssoLoginMAC(state, value string) string {
	return crypto.ComputeHMACSHA256([]byte("kypulse:sso-login\x00"+state+"\x00"+value), s.config.Security.SessionSecret)
}

// readSSOLoginProof returns the nonce and the start of an ssoLoginProof made for state.
func (s *Server) readSSOLoginProof(state, proof string) (nonce string, begun time.Time, ok bool) {
	parts := strings.Split(proof, ".")
	if len(parts) != 3 || !hmac.Equal([]byte(parts[2]), []byte(s.ssoLoginMAC(state, parts[0]+"."+parts[1]))) {
		return "", time.Time{}, false
	}
	us, err := strconv.ParseInt(parts[1], 10, 64)
	return parts[0], time.UnixMicro(us).UTC(), err == nil
}

// ssoLoginExpired answers store.ErrLoginExpired.
const ssoLoginExpired = "This sign-in took too long; sign in again"

const ssoCallbackPath = "/api/sso/kysignon/callback"

func (s *Server) setSSOCookie(w http.ResponseWriter, name, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name:     name,
		Value:    value,
		Path:     ssoCallbackPath,
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   s.config.Security.CookieSecure,
		SameSite: http.SameSiteLaxMode,
	})
}

func (s *Server) handleKySignOnCallback(w http.ResponseWriter, r *http.Request) {
	if !s.ssoOn() {
		s.writeError(w, http.StatusNotFound, "SSO is not enabled")
		return
	}
	code := r.URL.Query().Get("code")
	state := r.URL.Query().Get("state")

	// One attempt per login: the verifier and nonce are spent whatever happens next.
	s.setSSOCookie(w, "ky_pkce_"+state, "", -1)
	s.setSSOCookie(w, "ky_nonce_"+state, "", -1)
	s.setSSOCookie(w, "ky_stepup_"+state, "", -1)

	cookie, err := r.Cookie("ky_pkce_" + state)
	if err != nil || cookie.Value == "" {
		s.writeError(w, http.StatusBadRequest, "Invalid or expired SSO state")
		return
	}
	verifier := cookie.Value
	nonceCookie, err := r.Cookie("ky_nonce_" + state)
	if err != nil {
		s.writeError(w, http.StatusBadRequest, "Invalid or expired SSO nonce")
		return
	}
	nonce, begun, ok := s.readSSOLoginProof(state, nonceCookie.Value)
	if !ok {
		s.writeError(w, http.StatusBadRequest, "Invalid or expired SSO nonce")
		return
	}

	redirectURI := s.config.Server.AppURL + ssoCallbackPath
	claims, err := s.kysignon.ExchangeCode(r.Context(), code, verifier, redirectURI, nonce)
	if err != nil {
		// The cause may quote the identity provider's response body: log it, never return it.
		s.lg.Log(r.Context(), evSSOFailed, logging.Err(err))
		s.writeError(w, http.StatusUnauthorized, "SSO sign-in failed")
		return
	}

	// Upsert user
	role, claimed := claims.LocalRole()
	user, err := s.store.Users().GetUserBySSO(r.Context(), "kysignon", claims.Subject)
	switch {
	case errors.Is(err, store.ErrNotFound) && s.config.SSO.AutoProvision:
		user = &store.User{
			ID:          fmt.Sprintf("usr_%s", crypto.RandomHex(12)),
			Username:    claims.PreferredUsername,
			Email:       claims.Email,
			DisplayName: claims.Name,
			Role:        sso.RoleFor(role), // viewer when the token has no role claim
			Status:      "active",
			SSOProvider: "kysignon",
			SSOSubject:  claims.Subject,
		}
		if err := s.store.Users().CreateSSOUser(r.Context(), user, begun); errors.Is(err, store.ErrDirectoryRemoved) {
			s.writeError(w, http.StatusForbidden, "Account is disabled or inactive")
			return
		} else if errors.Is(err, store.ErrSSOSessionEnded) {
			s.writeError(w, http.StatusUnauthorized, "SSO session already ended")
			return
		} else if errors.Is(err, store.ErrLoginExpired) {
			s.writeError(w, http.StatusUnauthorized, ssoLoginExpired)
			return
		} else if errors.Is(err, store.ErrAlreadyExists) {
			// Another account, local or federated, already holds this username.
			s.writeError(w, http.StatusConflict, "An account with this username already exists here; ask an administrator")
			return
		} else if err != nil {
			s.writeError(w, http.StatusInternalServerError, "Failed to provision SSO user")
			return
		}
	case errors.Is(err, store.ErrNotFound):
		s.writeError(w, http.StatusForbidden, "User account not provisioned")
		return
	case err != nil:
		s.writeError(w, http.StatusInternalServerError, "Authentication error")
		return
	case user.Status != "active":
		s.writeError(w, http.StatusForbidden, "Account is disabled or inactive")
		return
	default:
		// KyIdentity is the authority for an SSO user's role, except an installer-owned
		// identity's, which the installer directory governs. A token with no role claim
		// leaves the role as it is.
		if claimed && !s.applySSORole(w, r, user, role, begun) {
			return
		}
	}

	// A step-up must show KyIdentity checked the credentials after it started (a minute's
	// leeway for clocks); a silent sign-in on a live KyIdentity session proves nothing.
	var stepUpAt time.Time
	if c, err := r.Cookie("ky_stepup_" + state); err == nil && c.Value != "" {
		started, mac, _ := strings.Cut(c.Value, ".")
		start, err := strconv.ParseInt(started, 10, 64)
		if err != nil || !hmac.Equal([]byte(mac), []byte(s.stepUpMAC(state, started))) || claims.AuthTime.IsZero() || claims.AuthTime.Before(time.Unix(start, 0).Add(-time.Minute)) {
			s.writeError(w, http.StatusUnauthorized, "KyIdentity did not ask for your password again, so this sign-in cannot confirm it is you")
			return
		}
		stepUpAt = claims.AuthTime
	}
	_, _, err = s.sessions.IssueSSOSession(r.Context(), w, r, user, claims.SessionID, begun, claims.IssuedAt, stepUpAt)
	if errors.Is(err, store.ErrSSOSessionEnded) {
		s.writeError(w, http.StatusUnauthorized, "SSO session already ended")
		return
	}
	if errors.Is(err, store.ErrLoginExpired) {
		s.writeError(w, http.StatusUnauthorized, ssoLoginExpired)
		return
	}
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Session creation failed")
		return
	}

	if !stepUpAt.IsZero() {
		http.Redirect(w, r, "/#/logs", http.StatusFound) // the only step-up is for log pairing
		return
	}
	http.Redirect(w, r, "/", http.StatusFound)
}

// stepUpMAC binds a step-up's start time to its OAuth state, so the browser cannot edit it.
func (s *Server) stepUpMAC(state, started string) string {
	return crypto.ComputeHMACSHA256([]byte("kypulse:sso-step-up\x00"+state+"\x00"+started), s.config.Security.SessionSecret)
}

// applySSORole moves a non-installer-owned user to role and ends every session they hold,
// before the new one is issued. Administrator withdrawn since the sign-in began stays withdrawn:
// they sign in with the role they have. It reports false after writing an error.
func (s *Server) applySSORole(w http.ResponseWriter, r *http.Request, user *store.User, role string, begun time.Time) bool {
	if user.Role == role {
		return true
	}
	_, err := s.store.Settings().GetSetting(r.Context(), store.InstallerUserKey(s.config.SSO.KySignOnIssuer, user.SSOSubject))
	if err == nil {
		return true
	}
	if !errors.Is(err, store.ErrNotFound) {
		s.writeError(w, http.StatusInternalServerError, "Authentication error")
		return false
	}
	from := user.Role
	err = s.store.Users().ChangeRole(r.Context(), user.ID, from, role, begun)
	if errors.Is(err, store.ErrRoleWithdrawn) {
		return true
	}
	if errors.Is(err, store.ErrLoginExpired) {
		s.writeError(w, http.StatusUnauthorized, ssoLoginExpired)
		return false
	}
	if errors.Is(err, store.ErrAlreadyExists) {
		s.writeError(w, http.StatusConflict, "Your account changed while you were signing in; sign in again")
		return false
	}
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "Authentication error")
		return false
	}
	user.Role = role
	s.audit(r.Context(), user.ID, r, "auth.sso_role_changed", "user", "from="+from+" to="+role)
	return true
}

// evDirectoryLegacyRefused records deliveries in the retired KySignOn directory format: at most
// once an hour, with how many were refused since the previous line and nothing from a request.
var evDirectoryLegacyRefused = logging.DeclareEvent("directory_legacy_refused", "directory deliveries in the retired KySignOn format refused; update KyIdentity", slog.LevelWarn)

var directoryLegacyCount = logging.DeclareInt("refused")

// legacyDirectoryLogEvery bounds how often a refused old-format delivery is logged.
const legacyDirectoryLogEvery = time.Hour

// legacyDirectoryRefusals counts old-format deliveries between two log lines.
type legacyDirectoryRefusals struct {
	mu     sync.Mutex
	count  int64
	logged time.Time
}

// noteLegacyDirectory counts one refused old-format delivery and logs the count when the previous
// line is an hour old or there was none.
func (s *Server) noteLegacyDirectory(now time.Time) {
	l := &s.legacyDirectory
	l.mu.Lock()
	l.count++
	n := l.count
	due := l.logged.IsZero() || now.Sub(l.logged) >= legacyDirectoryLogEvery
	if due {
		l.count, l.logged = 0, now
	}
	l.mu.Unlock()
	if due {
		s.lg.Log(context.Background(), evDirectoryLegacyRefused, directoryLegacyCount(n))
	}
}

// legacyDirectorySignature reports the retired format's signature: the bare lowercase hex
// HMAC-SHA256 of the body, in X-KySignOn-Signature or X-Signature-SHA256.
func legacyDirectorySignature(r *http.Request) bool {
	sig := r.Header.Get(syncauth.HeaderSignature)
	if sig == "" {
		sig = r.Header.Get("X-Signature-SHA256")
	}
	if len(sig) != 64 {
		return false
	}
	for _, c := range sig {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// handleKySignOnSyncWebhook is the directory route a KyIdentity connector may still name. A
// syncauth v1 delivery is the installer directory's. The pre-release KySignOn format (hex HMAC of a
// flat body, no revision) is retired: no released KyIdentity sends it, so it is refused for good
// with 410. Any other signature header, or none, is 401 as on the installer route. Neither reads
// the body or checks a signature, and only the 410 is counted toward the hourly log line.
func (s *Server) handleKySignOnSyncWebhook(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		s.writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
		return
	}
	if strings.HasPrefix(r.Header.Get(syncauth.HeaderSignature), "v1=") {
		s.handleInstallerDirectory(w, r)
		return
	}
	if !legacyDirectorySignature(r) {
		s.writeError(w, http.StatusUnauthorized, "Invalid directory signature")
		return
	}
	s.noteLegacyDirectory(time.Now())
	s.writeJSON(w, http.StatusGone, map[string]string{"error": "Update KyIdentity to 0.4.0 or later; this directory format is no longer accepted", "code": "directory_format_retired"})
}

// ssoLogoutFence outlives the 5-minute login callback window, so a logout that lands
// while the browser is still finishing that login also ends it.
const ssoLogoutFence = 10 * time.Minute

// handleKySignOnBackchannelLogout is the OpenID Connect Back-Channel Logout receiver: KySignOn
// POSTs a signed logout_token when a login ends, and every local session of it ends here.
func (s *Server) handleKySignOnBackchannelLogout(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	claims, err := s.kysignon.VerifyLogoutToken(r.Context(), r.PostFormValue("logout_token"))
	if err != nil {
		s.writeError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	fenceUntil := time.Now().Add(ssoLogoutFence)
	if claims.SessionID != "" {
		err = s.store.Sessions().EndSSOSession(r.Context(), claims.SessionID, fenceUntil)
	} else {
		// iat has whole-second precision: round up so a login from that same second ends too.
		err = s.store.Sessions().EndSSOSubject(r.Context(), "kysignon", claims.Subject, claims.IssuedAt.Add(time.Second), fenceUntil)
	}
	if err != nil {
		s.writeError(w, http.StatusInternalServerError, "logout failed")
		return
	}
	s.audit(r.Context(), "", r, "auth.sso_backchannel_logout", "session", "")
	w.WriteHeader(http.StatusOK)
}

func (s *Server) handleSAMLMetadata(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/xml")
	_, _ = w.Write([]byte(s.saml.GenerateMetadata()))
}
